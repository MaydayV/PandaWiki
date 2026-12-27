package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetKbIDPutQueryAndBodyConsistency(t *testing.T) {
	e := echo.New()

	t.Run("matching query and body succeeds", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/github_sync/config?kb_id=kb-1", strings.NewReader(`{"kb_id":"kb-1","repo":"a/b"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		kbID, err := GetKbID(c)
		require.NoError(t, err)
		assert.Equal(t, "kb-1", kbID)
	})

	t.Run("conflicting query and body fails closed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/github_sync/config?kb_id=kb-victim", strings.NewReader(`{"kb_id":"kb-attacker"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		_, err := GetKbID(c)
		assert.ErrorIs(t, err, ErrConflictingKBID)
	})

	t.Run("query fallback when body omits kb_id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/github_sync/config?kb_id=kb-2", strings.NewReader(`{"repo":"a/b"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		kbID, err := GetKbID(c)
		require.NoError(t, err)
		assert.Equal(t, "kb-2", kbID)
	})

	t.Run("oversized non-multipart body rejected before buffering", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), maxNonMultipartBodyProbeBytes+10)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/node/update", bytes.NewReader(oversized))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		_, err := GetKbID(c)
		assert.ErrorIs(t, err, ErrRequestBodyTooLarge)
	})
}
