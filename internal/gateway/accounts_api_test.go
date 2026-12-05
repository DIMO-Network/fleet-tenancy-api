package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testJWT    = "dev-jwt"
	testEmail  = "owner@example.com"
	testWallet = "0xBbbBBB0000000000000000000000000000000002"
	testSigner = "0xAAaaAa0000000000000000000000000000000001"
)

// accountsServer stands in for the Accounts service. handle answers every
// request; calls counts them, so a test can tell an answer from a retry.
func accountsServer(t *testing.T, handle http.HandlerFunc) (*accountsAPIService, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)
	logger := zerolog.Nop()
	svc := NewAccountsAPIService(&logger, *base).(*accountsAPIService)
	svc.retryDelay = time.Millisecond
	return svc, calls
}

// v2Error writes accounts' v2 error body.
func v2Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// The extended view accounts answers a lookup made with a developer JWT.
const extendedAccount = `{"subOrganizationId":"sub-1","isDeployed":true,"hasPasskey":false,` +
	`"hasPhone":false,"emailVerified":true,"walletAddress":"` + testWallet + `","email":"` + testEmail +
	`","providedSignerAddress":"` + testSigner + `","authenticators":[]}`

func TestGetAccountByEmail_CallsTheServerLookup(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v2/server/accounts", r.URL.Path)
		assert.Equal(t, testEmail, r.URL.Query().Get("email"))
		assert.Empty(t, r.URL.Query().Get("walletAddress"))
		assert.Equal(t, "Bearer "+testJWT, r.Header.Get("Authorization"),
			"the JWT is what makes the answer the extended view, with the wallet")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, extendedAccount)
	})

	acct, err := svc.GetAccountByEmail(testEmail, testJWT)

	require.NoError(t, err)
	assert.Equal(t, testWallet, acct.WalletAddress)
	assert.Equal(t, testSigner, acct.ProvidedSignerAddress)
	assert.EqualValues(t, 1, calls.Load())
}

func TestGetAccountByWallet_CallsTheServerLookup(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v2/server/accounts", r.URL.Path)
		assert.Equal(t, testWallet, r.URL.Query().Get("walletAddress"))
		assert.Empty(t, r.URL.Query().Get("email"))
		assert.Equal(t, "Bearer "+testJWT, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, extendedAccount)
	})

	acct, err := svc.GetAccountByWallet(testWallet, testJWT)

	require.NoError(t, err)
	assert.Equal(t, testWallet, acct.WalletAddress)
	assert.Equal(t, testSigner, acct.ProvidedSignerAddress)
	assert.EqualValues(t, 1, calls.Load())
}

// 404 keeps its meaning across the move: no account, which provisioning reads
// as "create it" and the signer gate as "no shared account".
func TestLookups_404IsErrAccountNotFound(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		v2Error(w, http.StatusNotFound, "not_found", "account not found")
	})

	_, err := svc.GetAccountByEmail(testEmail, testJWT)
	assert.ErrorIs(t, err, ErrAccountNotFound)
	_, err = svc.GetAccountByWallet(testWallet, testJWT)
	assert.ErrorIs(t, err, ErrAccountNotFound)
	assert.EqualValues(t, 2, calls.Load(), "a 404 is an answer, not retried")
}

// Only accounts' own not_found means "no account". A 404 from anything else
// (accounts rolled back to a build without /api/v2, a wrong
// ACCOUNTS_API_ENDPOINT, a proxy's page) says nothing about the owner, and
// read as "no account" the signer gate would store it as a 24-hour negative.
func TestLookups_404WithoutNotFoundCodeIsAFailure(t *testing.T) {
	for name, handle := range map[string]http.HandlerFunc{
		"html page": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>404: This page could not be found.</body></html>")
		},
		"empty body": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
		"another code": func(w http.ResponseWriter, _ *http.Request) {
			v2Error(w, http.StatusNotFound, "route_not_found", "no such route")
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, calls := accountsServer(t, handle)

			_, err := svc.GetAccountByEmail(testEmail, testJWT)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrAccountNotFound)
			assert.Contains(t, err.Error(), "404")

			_, err = svc.GetAccountByWallet(testWallet, testJWT)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrAccountNotFound)
			assert.EqualValues(t, 2, calls.Load(), "a 4xx is an answer, not retried")
		})
	}
}

// An ambiguous email is 409 now. It is a failure, as v1's 400 was, never
// "not found" (which would make provisioning try to create the account).
func TestLookups_409IsAFailure(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		v2Error(w, http.StatusConflict, "conflict", "ambiguous account; contact support")
	})

	_, err := svc.GetAccountByEmail(testEmail, testJWT)

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrAccountNotFound)
	var limited *RateLimitedError
	assert.False(t, errors.As(err, &limited))
	assert.Contains(t, err.Error(), "409")
	assert.EqualValues(t, 1, calls.Load(), "a 4xx is an answer, not retried")
}

// The gateway reports a 429's Retry-After and does not wait itself: it has no
// context, and the caller with one decides.
func TestLookups_429CarriesRetryAfter(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "17")
		v2Error(w, http.StatusTooManyRequests, "rate_limited", "too many requests, retry shortly")
	})

	for name, call := range map[string]func() error{
		"by email":  func() error { _, err := svc.GetAccountByEmail(testEmail, testJWT); return err },
		"by wallet": func() error { _, err := svc.GetAccountByWallet(testWallet, testJWT); return err },
	} {
		t.Run(name, func(t *testing.T) {
			before := calls.Load()
			err := call()

			var limited *RateLimitedError
			require.ErrorAs(t, err, &limited)
			assert.Equal(t, 17*time.Second, limited.RetryAfter)
			assert.NotErrorIs(t, err, ErrAccountNotFound)
			assert.EqualValues(t, 1, calls.Load()-before, "the gateway does not retry a 429 itself")
		})
	}
}

func TestLookups_429WithoutRetryAfterUsesTheDefault(t *testing.T) {
	svc, _ := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		v2Error(w, http.StatusTooManyRequests, "rate_limited", "too many requests, retry shortly")
	})

	_, err := svc.GetAccountByWallet(testWallet, testJWT)

	var limited *RateLimitedError
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, defaultRetryAfter, limited.RetryAfter)
}

// The lookups left shttp; the retry it gave them on a 5xx stays.
func TestLookups_5xxIsRetried(t *testing.T) {
	var seen atomic.Int32
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if seen.Add(1) < lookupAttempts {
			v2Error(w, http.StatusServiceUnavailable, "unavailable", "identity API unavailable")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, extendedAccount)
	})

	acct, err := svc.GetAccountByWallet(testWallet, testJWT)

	require.NoError(t, err)
	assert.Equal(t, testSigner, acct.ProvidedSignerAddress)
	assert.EqualValues(t, lookupAttempts, calls.Load())
}

func TestLookups_5xxGivesUpAfterTheAttempts(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		v2Error(w, http.StatusServiceUnavailable, "unavailable", "identity API unavailable")
	})

	_, err := svc.GetAccountByEmail(testEmail, testJWT)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
	assert.EqualValues(t, lookupAttempts, calls.Load())
}

// The shared create moved to /api/v2/server/shared-accounts with v1's body
// minus the phone, which the route refuses. 201 is its success; 200 was taken
// before and still is.
func TestCreateAccount_CallsTheSharedCreate(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			svc, calls := accountsServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v2/server/shared-accounts", r.URL.Path)
				assert.Equal(t, "Bearer "+testJWT, r.Header.Get("Authorization"))
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, map[string]any{"email": testEmail, "providedSignerAddress": testSigner}, body,
					"exactly email and providedSignerAddress: a phone is refused")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"walletAddress":"`+testWallet+`"}`)
			})

			acct, err := svc.CreateAccount(testEmail, testSigner, testJWT)

			require.NoError(t, err)
			assert.Equal(t, testWallet, acct.WalletAddress)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

// "User already exists" is 409 now (v1: 400). Still a failure, not retried.
func TestCreateAccount_409IsAFailure(t *testing.T) {
	svc, calls := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		v2Error(w, http.StatusConflict, "conflict", "User already exists")
	})

	_, err := svc.CreateAccount(testEmail, testSigner, testJWT)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "409")
	assert.EqualValues(t, 1, calls.Load())
}

func TestCreateAccount_ErrorsAreFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusNotFound, "not_found"},
		{http.StatusUnauthorized, "unauthenticated"},
		{http.StatusTooManyRequests, "rate_limited"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			svc, _ := accountsServer(t, func(w http.ResponseWriter, _ *http.Request) {
				v2Error(w, tc.status, tc.code, tc.code)
			})

			acct, err := svc.CreateAccount(testEmail, testSigner, testJWT)

			require.Error(t, err)
			assert.Nil(t, acct)
		})
	}
}

func TestRetryAfter(t *testing.T) {
	assert.Equal(t, 42*time.Second, retryAfter("42"))
	assert.Equal(t, time.Duration(0), retryAfter("0"))
	assert.Equal(t, defaultRetryAfter, retryAfter(""))
	assert.Equal(t, defaultRetryAfter, retryAfter("-3"))
	assert.Equal(t, defaultRetryAfter, retryAfter("Wed, 21 Oct 2015 07:28:00 GMT"))
}
