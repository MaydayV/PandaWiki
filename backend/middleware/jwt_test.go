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

	t.Run("malformed JSON body rejected instead of falling back to query (F2)", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/knowledge_base/release?kb_id=kb-allowed", strings.NewReader(`{"kb_id": invalid}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		_, err := GetKbID(c)
		assert.ErrorIs(t, err, ErrInvalidRequestBody)
	})

	t.Run("knowledge_base subroute ignores body id and authorizes kb_id (F2)", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/knowledge_base/release", strings.NewReader(`{"id":"kb-attacker","kb_id":"kb-victim"}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		c := e.NewContext(req, httptest.NewRecorder())

		kbID, err := GetKbID(c)
		require.NoError(t, err)
		assert.Equal(t, "kb-victim", kbID)
	})

	t.Run("knowledge_base detail route authorizes id and rejects conflicting kb_id (F2)", func(t *testing.T) {
		reqOK := httptest.NewRequest(http.MethodPut, "/api/v1/knowledge_base/detail", strings.NewReader(`{"id":"kb-1","name":"Wiki"}`))
		reqOK.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		kbID, err := GetKbID(e.NewContext(reqOK, httptest.NewRecorder()))
		require.NoError(t, err)
		assert.Equal(t, "kb-1", kbID)

		reqBad := httptest.NewRequest(http.MethodPut, "/api/v1/knowledge_base/detail", strings.NewReader(`{"id":"kb-1","kb_id":"kb-2"}`))
		reqBad.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		_, err = GetKbID(e.NewContext(reqBad, httptest.NewRecorder()))
		assert.ErrorIs(t, err, ErrConflictingKBID)
	})
}
