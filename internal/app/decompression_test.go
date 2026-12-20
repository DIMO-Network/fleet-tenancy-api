package app

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/DIMO-Network/fleet-tenancy-api/internal/config"
	"github.com/DIMO-Network/server-garage/pkg/fibercommon"
	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func oversizedGzipRequest(t *testing.T, path string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(make([]byte, fibercommon.DefaultMaxDecompressedBodyBytes+1))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	return req
}

func TestAppsBoundDecompressedBody(t *testing.T) {
	logger := zerolog.Nop()
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer jwks.Close()
	jwksURL, err := url.Parse(jwks.URL)
	require.NoError(t, err)
	settings := &config.Settings{
		PostmarkWebhookSecret: "a-secret-long-enough-to-be-real",
		JwtKeySetURL:          *jwksURL,
	}
	apps := map[string]*fiber.App{
		"api":     App(settings, &logger, "test", nil, nil),
		"webhook": WebhookApp(settings, &logger, nil),
	}
	for name, app := range apps {
		t.Run(name, func(t *testing.T) {
			resp, err := app.Test(oversizedGzipRequest(t, "/webhooks/postmark"), -1)
			require.NoError(t, err)
			defer resp.Body.Close() //nolint:errcheck
			require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		})
	}
}
