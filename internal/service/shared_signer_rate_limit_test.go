package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DIMO-Network/fleet-tenancy-api/internal/config"
	"github.com/DIMO-Network/fleet-tenancy-api/internal/gateway"
	"github.com/DIMO-Network/fleet-tenancy-api/internal/models"
	"github.com/lib/pq"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limitedAccounts answers 429 to the first `limited` by-wallet lookups, then
// what the embedded fake would.
type limitedAccounts struct {
	fakeAccounts
	limited    int
	retryAfter time.Duration
	calls      int
}

func (l *limitedAccounts) GetAccountByWallet(w, j string) (*gateway.Account, error) {
	l.calls++
	if l.calls <= l.limited {
		return nil, &gateway.RateLimitedError{RetryAfter: l.retryAfter}
	}
	return l.fakeAccounts.GetAccountByWallet(w, j)
}

func limitedOwner(limited int, retryAfter time.Duration) *limitedAccounts {
	return &limitedAccounts{
		fakeAccounts: fakeAccounts{byWallet: map[string]*gateway.Account{
			lower(ownerWallet): {WalletAddress: ownerWallet, ProvidedSignerAddress: tenantSigner},
		}},
		limited:    limited,
		retryAfter: retryAfter,
	}
}

func bareSigner(accounts gateway.AccountsAPI) *SharedSignerService {
	return &SharedSignerService{logger: zerolog.Nop(), accounts: accounts}
}

// The warm job has no deadline: it sits out Retry-After and asks again, so a
// rate-limited run still learns the answer.
func TestLookupSigner_WaitsOutA429WithNoDeadline(t *testing.T) {
	accounts := limitedOwner(rateLimitedAttempts-1, 5*time.Millisecond)

	signer, err := bareSigner(accounts).lookupSigner(context.Background(), ownerWallet, "jwt")

	require.NoError(t, err)
	assert.Equal(t, tenantSigner, signer)
	assert.Equal(t, rateLimitedAttempts, accounts.calls)
}

// Bounded: an owner that is still rate limited after rateLimitedAttempts is a
// failed lookup, which the warm job counts and exits non-zero on.
func TestLookupSigner_GivesUpAfterTheBoundedAttempts(t *testing.T) {
	accounts := limitedOwner(100, time.Millisecond)

	_, err := bareSigner(accounts).lookupSigner(context.Background(), ownerWallet, "jwt")

	var limited *gateway.RateLimitedError
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, rateLimitedAttempts, accounts.calls)
}

// The request path's budget is shorter than the window. The 429 comes back at
// once as a failure, not as a wait that ends in context.DeadlineExceeded:
// resolveMany would file that owner as unresolved, and MaySignFor reads
// unresolved as a denial.
func TestLookupSigner_A429PastTheDeadlineFailsAtOnce(t *testing.T) {
	accounts := limitedOwner(100, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	started := time.Now()
	_, err := bareSigner(accounts).lookupSigner(ctx, ownerWallet, "jwt")

	var limited *gateway.RateLimitedError
	require.ErrorAs(t, err, &limited)
	assert.False(t, errors.Is(err, context.DeadlineExceeded))
	assert.Equal(t, 1, accounts.calls)
	assert.Less(t, time.Since(started), 500*time.Millisecond, "nothing waited on a window the budget cannot reach")
}

func limitedSignerFixture(t *testing.T, accounts gateway.AccountsAPI) *SharedSignerService {
	t.Helper()
	logger := zerolog.Nop()
	creds := &fakeCreds{
		minted:    &models.MintedToken{Token: "jwt", ClientID: "0xclient"},
		effective: &EffectiveCredential{TenantID: "t1", ClientID: "0xclient", SignerAddress: tenantSigner},
	}
	store := testStore(t)
	wipe := func() {
		_, _ = store.DBS().Writer.Exec(`DELETE FROM shared_accounts WHERE lower(wallet) = ANY($1)`,
			pq.Array([]string{lower(ownerWallet)}))
	}
	wipe()
	t.Cleanup(wipe)
	return NewSharedSignerService(&logger, accounts, creds, NewSharedAccountStore(store), &config.Settings{})
}

// THE DISTINCTION THIS SERVICE EXISTS TO KEEP, for the new failure. A rate
// limit is accounts-api saying "not now", never "this owner said no": MaySignFor
// must fail as an upstream error (502, and River retries a share job), not as
// ErrSignerNotAuthorized.
func TestMaySignFor_RateLimitIsAnUpstreamFailureNotADenial(t *testing.T) {
	svc := limitedSignerFixture(t, limitedOwner(100, time.Minute))

	err := svc.MaySignFor(context.Background(), "t1", ownerWallet)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrSignerNotAuthorized)
	var limited *gateway.RateLimitedError
	assert.ErrorAs(t, err, &limited)
}

// The warm path end to end: rate limited once, it waits, asks again and
// records the positive.
func TestWarm_RecoversFromA429(t *testing.T) {
	accounts := limitedOwner(1, 5*time.Millisecond)
	svc := limitedSignerFixture(t, accounts)

	res, err := svc.Warm(context.Background(), "t1", []string{ownerWallet}, 1)

	require.NoError(t, err)
	assert.Equal(t, 1, res.Positive)
	assert.Zero(t, res.Failed)
	assert.Equal(t, 2, accounts.calls)
}
