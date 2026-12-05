package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	shttp "github.com/DIMO-Network/shared/pkg/http"
	"github.com/rs/zerolog"
)

const accountsAPITimeout = 60 * time.Second

// The Accounts service's server-to-server routes. They replaced v1's
// GET /api/account and POST /api/shared/account/email, which accounts removed
// (DIMO-Network/accounts#76), with the same success bodies: the lookup answers
// 200 and the shared create 201.
const (
	accountsLookupPath = "/api/v2/server/accounts"
	sharedAccountsPath = "/api/v2/server/shared-accounts"
)

const (
	// lookupAttempts and lookupRetryDelay keep the retry the lookups had on
	// shttp.WithRetry(3): a transport failure or a 5xx is tried again, after
	// 500ms and then a second; every 4xx is an answer.
	lookupAttempts   = 3
	lookupRetryDelay = 500 * time.Millisecond

	// defaultRetryAfter is the wait reported for a 429 with no usable
	// Retry-After. Accounts always sends one; this only covers a proxy's 429.
	defaultRetryAfter = 5 * time.Second
)

// ErrAccountNotFound is the Accounts service's 404: no account exists for the
// email. Provisioning distinguishes it from every other failure — this one
// means "create it", the rest mean "stop".
var ErrAccountNotFound = errors.New("account not found")

// RateLimitedError is the Accounts service's 429 on a lookup. Its server routes
// allow 60 requests a minute per IP per route, unless the caller's license is
// on the route's allowlist (ACCOUNT_LOOKUP_ALLOWED_JWT_CALLER_ADDRESSES for
// lookups). RetryAfter is what its Retry-After header said: the seconds left in
// the current one-minute window.
//
// The gateway reports the wait rather than sleeping through it. It has no
// context, and the request path's lookups run under a three-second budget that
// a minute's sleep would blow; the caller that holds the context decides.
type RateLimitedError struct {
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("accounts-api rate limited the request (429); retry after %s", e.RetryAfter)
}

// AccountsAPI is the slice of the DIMO Accounts service this service needs:
// resolve an email to a wallet (creating the account when it does not exist)
// for provisioning, and read an account by wallet for vehicle sharing.
//
// Ported from kaufmann-oracle's client. It was trimmed to email lookups when
// provisioning was the only caller; sharing needs the wallet direction back,
// because the question it asks — did this owner authorise our signer? — starts
// from an on-chain owner address and never sees an email.
type AccountsAPI interface {
	// GetAccountByEmail resolves an email to its account. developerJWT is
	// required: the Accounts service only echoes walletAddress (the Extended
	// response) to allowlisted developer-license callers, and an account
	// without a wallet is useless to a membership write. A 429 comes back as
	// *RateLimitedError.
	GetAccountByEmail(email, developerJWT string) (*Account, error)
	// CreateAccount registers a new account for the email, associating
	// providedSignerAddress — the acting tenant's signer — so the tenant can
	// operate on the account's kernel. The Accounts service requires the
	// developer JWT on this endpoint, from a license on its
	// SHARED_ACCOUNT_ALLOWED_JWT_CALLER_ADDRESSES.
	CreateAccount(email, providedSignerAddress, developerJWT string) (*Account, error)
	// GetAccountByWallet reads an account by its wallet address, for the
	// signing-authority check behind vehicle sharing. Returns
	// ErrAccountNotFound when the wallet has no DIMO account — which is a
	// normal answer, not a failure: a vehicle can be owned by any address,
	// including one that never went through accounts-api. A 429 comes back as
	// *RateLimitedError.
	GetAccountByWallet(wallet, developerJWT string) (*Account, error)
}

// Account is the subset of the Accounts-service response shapes this service
// consumes. GET and POST return different payloads upstream; both carry the
// wallet, which is all a membership needs.
type Account struct {
	WalletAddress string `json:"walletAddress"`

	// ProvidedSignerAddress is the signer registered on the account's kernel
	// when it was created, as a secondary weighted-ECDSA validator. It is the
	// live answer to "may this tenant sign for this owner?" and the only
	// authoritative one — the local users.shared_account_signer_address column
	// is provenance written by one code path, and is empty for every owner
	// whose account kaufmann-oracle created.
	ProvidedSignerAddress string `json:"providedSignerAddress"`
}

type accountsAPIService struct {
	baseURL url.URL
	logger  zerolog.Logger
	// client serves the lookups; the create still goes through shttp.
	client *http.Client
	// retryDelay is lookupRetryDelay, held on the instance so a test can
	// retry a 5xx without waiting a second and a half.
	retryDelay time.Duration
}

func NewAccountsAPIService(logger *zerolog.Logger, baseURL url.URL) AccountsAPI {
	return &accountsAPIService{
		baseURL:    baseURL,
		logger:     logger.With().Str("component", "accounts-api").Logger(),
		client:     &http.Client{Timeout: accountsAPITimeout},
		retryDelay: lookupRetryDelay,
	}
}

func (a *accountsAPIService) GetAccountByEmail(email, developerJWT string) (*Account, error) {
	if email == "" {
		return nil, errors.New("email is required")
	}
	if a.baseURL.String() == "" {
		return nil, fmt.Errorf("ACCOUNTS_API_ENDPOINT is not configured")
	}

	acct, err := a.lookup(url.Values{"email": {email}}, developerJWT)
	if err != nil && !errors.Is(err, ErrAccountNotFound) {
		return nil, fmt.Errorf("accounts-api GET %s: %w", accountsLookupPath, err)
	}
	return acct, err
}

func (a *accountsAPIService) CreateAccount(email, providedSignerAddress, developerJWT string) (*Account, error) {
	if email == "" || providedSignerAddress == "" || developerJWT == "" {
		return nil, errors.New("email, providedSignerAddress and developerJWT are required")
	}
	if a.baseURL.String() == "" {
		return nil, fmt.Errorf("ACCOUNTS_API_ENDPOINT is not configured")
	}

	headers := map[string]string{"Authorization": "Bearer " + developerJWT}
	hcw, _ := shttp.NewClientWrapper(a.baseURL.String(), "", accountsAPITimeout, headers, true, shttp.WithRetry(3))

	// No phone: the route refuses one (400) unless it is null or left out.
	payload, err := json.Marshal(map[string]string{
		"email":                 email,
		"providedSignerAddress": providedSignerAddress,
	})
	if err != nil {
		return nil, err
	}
	// Success is 201, which shttp takes as it takes any 2xx. A taken email is
	// 409 (v1 answered 400); either is a failure here, as it was.
	resp, err := hcw.ExecuteRequest(sharedAccountsPath, "POST", payload)
	if err != nil {
		return nil, fmt.Errorf("accounts-api POST %s: %w", sharedAccountsPath, err)
	}
	return decodeAccount(resp.Body)
}

func (a *accountsAPIService) GetAccountByWallet(wallet, developerJWT string) (*Account, error) {
	if wallet == "" {
		return nil, errors.New("wallet is required")
	}
	if a.baseURL.String() == "" {
		return nil, fmt.Errorf("ACCOUNTS_API_ENDPOINT is not configured")
	}

	acct, err := a.lookup(url.Values{"walletAddress": {wallet}}, developerJWT)
	if err != nil && !errors.Is(err, ErrAccountNotFound) {
		return nil, fmt.Errorf("accounts-api GET %s by wallet: %w", accountsLookupPath, err)
	}
	return acct, err
}

// lookup is GET /api/v2/server/accounts with the developer JWT, which makes
// the answer the extended view (with walletAddress). Accounts' 404 not_found
// is ErrAccountNotFound and a 429 is *RateLimitedError.
//
// Plain net/http rather than shttp, because shttp drops a failed response's
// headers and a 429's Retry-After is the one header this call needs. The retry
// shttp.WithRetry(3) gave the lookups is kept.
func (a *accountsAPIService) lookup(query url.Values, developerJWT string) (*Account, error) {
	target := a.baseURL.String() + accountsLookupPath + "?" + query.Encode()
	for attempt := 1; ; attempt++ {
		acct, retryable, err := a.lookupOnce(target, developerJWT)
		if !retryable || attempt >= lookupAttempts {
			return acct, err
		}
		time.Sleep(a.retryDelay * time.Duration(attempt))
	}
}

// lookupOnce sends one lookup. retryable is true for a transport failure or a
// 5xx, the failures shttp retried.
func (a *accountsAPIService) lookupOnce(target, developerJWT string) (acct *Account, retryable bool, err error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+developerJWT)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer func() {
		// Drained so the connection is reused: 404 is the common answer in a
		// bulk run, and shttp read every failed body in full.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
		acct, err := decodeAccount(resp.Body)
		return acct, false, err
	case code == http.StatusNotFound:
		// Only accounts' own {"error":{"code":"not_found"}} means no account.
		// Any other 404 (accounts rolled back to a build without /api/v2, a
		// wrong ACCOUNTS_API_ENDPOINT, a proxy's page) says nothing about the
		// owner, and read as "no account" the signer gate would store it as a
		// negative for a day.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if v2ErrorCode(body) == "not_found" {
			return nil, false, ErrAccountNotFound
		}
		return nil, false, fmt.Errorf("status %d without accounts' not_found: %.256s", code, body)
	case code == http.StatusTooManyRequests:
		return nil, false, &RateLimitedError{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	default:
		// The body is v2's {"error":{"code","message"}}, kept for the log.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, code >= 500, fmt.Errorf("status %d: %s", code, body)
	}
}

// v2ErrorCode is the code of accounts' v2 error body, {"error":{"code","message"}},
// or "" for any other body.
func v2ErrorCode(body []byte) string {
	var parsed struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return ""
	}
	return parsed.Error.Code
}

// retryAfter reads a 429's Retry-After, which accounts sends as whole seconds.
// Anything else (missing, an HTTP date, garbage) is defaultRetryAfter.
func retryAfter(header string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || secs < 0 {
		return defaultRetryAfter
	}
	return time.Duration(secs) * time.Second
}

func decodeAccount(body io.ReadCloser) (*Account, error) {
	defer body.Close() //nolint:errcheck
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("accounts-api response: %w", err)
	}
	var acct Account
	if err := json.Unmarshal(raw, &acct); err != nil {
		return nil, fmt.Errorf("accounts-api response: %w", err)
	}
	return &acct, nil
}
