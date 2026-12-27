package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyHandler(t *testing.T) {
	e := echo.New()

	t.Run("returns 200 when postgres and redis are healthy", func(t *testing.T) {
		h := newReadyHandler(
			func(context.Context) error { return nil },
			func(context.Context) error { return nil },
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		require.NoError(t, h(c))
		assert.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "ready", body["status"])
	})

	t.Run("returns 503 when postgres fails", func(t *testing.T) {
		h := newReadyHandler(
			func(context.Context) error { return errors.New("pg down") },
			func(context.Context) error { return nil },
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		require.NoError(t, h(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), "pg down")
	})

	t.Run("returns 503 when redis fails", func(t *testing.T) {
		h := newReadyHandler(
			func(context.Context) error { return nil },
			func(context.Context) error { return errors.New("redis down") },
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		require.NoError(t, h(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), "redis down")
	})
}
