package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyHandler(t *testing.T) {
	e := echo.New()

	t.Run("returns 200 when postgres and redis are healthy in parallel", func(t *testing.T) {
		h := newReadyHandler(
			nil,
			func(context.Context) error {
				time.Sleep(40 * time.Millisecond)
				return nil
			},
			func(context.Context) error {
				time.Sleep(40 * time.Millisecond)
				return nil
			},
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		start := time.Now()
		require.NoError(t, h(c))
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 75*time.Millisecond, "probes should execute in parallel")
		assert.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "ready", body["status"])
	})

	t.Run("returns 503 with sanitized status when postgres fails (F20)", func(t *testing.T) {
		h := newReadyHandler(
			nil,
			func(context.Context) error { return errors.New("dial tcp 10.0.0.5:5432: secret-dsn-err") },
			func(context.Context) error { return nil },
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		require.NoError(t, h(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret-dsn-err")
		assert.NotContains(t, rec.Body.String(), "10.0.0.5")
		assert.Contains(t, rec.Body.String(), `"postgres":"down"`)
		assert.Contains(t, rec.Body.String(), `"redis":"ok"`)
	})

	t.Run("returns 503 with sanitized status when redis fails (F20)", func(t *testing.T) {
		h := newReadyHandler(
			nil,
			func(context.Context) error { return nil },
			func(context.Context) error { return errors.New("NOAUTH Authentication required") },
		)
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ready", nil), rec)

		require.NoError(t, h(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.NotContains(t, rec.Body.String(), "NOAUTH")
		assert.Contains(t, rec.Body.String(), `"redis":"down"`)
	})
}
