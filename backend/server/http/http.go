package http

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/getsentry/sentry-go"
	sentryecho "github.com/getsentry/sentry-go/echo"
	"github.com/go-playground/validator"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	echoSwagger "github.com/swaggo/echo-swagger"
	middlewareOtel "go.opentelemetry.io/contrib/instrumentation/github.com/labstack/echo/otelecho"
	"golang.org/x/sync/errgroup"

	_ "github.com/chaitin/panda-wiki/docs"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/log"
	PWMiddleware "github.com/chaitin/panda-wiki/middleware"
	storecache "github.com/chaitin/panda-wiki/store/cache"
	storepg "github.com/chaitin/panda-wiki/store/pg"
)

type HTTPServer struct {
	Echo *echo.Echo
}

type echoValidator struct {
	validator *validator.Validate
}

func (v *echoValidator) Validate(i any) error {
	if err := v.validator.Struct(i); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return nil
}

func NewEcho(
	logger *log.Logger,
	config *config.Config,
	pwMiddleware *PWMiddleware.ReadOnlyMiddleware,
	sessionMiddleware *PWMiddleware.SessionMiddleware,
	db *storepg.DB,
	cacheStore *storecache.Cache,
) *echo.Echo {

	// Initialize Sentry if enabled
	if config.Sentry.Enabled && config.Sentry.DSN != "" {
		err := sentry.Init(sentry.ClientOptions{
			Dsn: config.Sentry.DSN,
		})
		if err != nil {
			logger.Error("Failed to initialize Sentry", log.Error(err))
		} else {
			logger.Info("Sentry initialized successfully")
			// Flush buffered events on the default client before the program terminates.
			defer sentry.Flush(2 * time.Second)
		}
	}

	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	// 必须最外层兜底：handler panic 不能击穿进程（Sentry 关闭时无任何兜底）
	e.Use(middleware.Recover())
	// 请求体上限：与 admin 代理一致，防止直连 8000 端口时无限上传
	e.Use(middleware.BodyLimit("1000M"))

	e.Binder = &MyBinder{}

	if os.Getenv("ENV") == "local" {
		e.Debug = true
		e.GET("/swagger/*", echoSwagger.WrapHandler)
	}
	// register validator
	e.Validator = &echoValidator{validator: validator.New()}

	// RealIP 来源：echo 默认直接信任 X-Forwarded-For/X-Real-IP，可被客户端伪造绕过
	// 登录限速与对话限频。TRUST_PROXY=true（经 caddy 反代部署，X-Real-IP 由
	// caddy 强制覆盖设置）时信任代理头，否则只用 TCP 对端地址。
	if config.HTTP.TrustProxy {
		e.IPExtractor = func(req *http.Request) string {
			if xrip := req.Header.Get("X-Real-IP"); xrip != "" {
				if ip := net.ParseIP(xrip); ip != nil {
					return xrip
				}
			}
			host, _, err := net.SplitHostPort(req.RemoteAddr)
			if err != nil {
				return req.RemoteAddr
			}
			return host
		}
	} else {
		e.IPExtractor = echo.ExtractIPDirect()
	}

	// Add Sentry middleware if enabled
	if config.Sentry.Enabled && config.Sentry.DSN != "" {
		e.Use(sentryecho.New(sentryecho.Options{
			Repanic: true,
			Timeout: 5 * time.Second,
		}))
		sentry.CaptureMessage("It works!")
	}

	if config.GetBool("apm.enabled") {
		e.Use(middlewareOtel.Middleware(config.GetString("apm.service_name")))
	}

	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogStatus:   true,
		LogURI:      true,
		LogLatency:  true,
		LogError:    true,
		LogMethod:   true,
		LogRemoteIP: true,
		HandleError: true, // forwards error to the global error handler, so it can decide appropriate status code
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			// Get the real IP address
			realIP := c.RealIP()
			method := c.Request().Method
			uri := v.URI
			status := v.Status
			latency := v.Latency.Milliseconds()
			if v.Error == nil {
				logger.LogAttrs(context.Background(), slog.LevelInfo, "REQUEST",
					slog.String("remote_ip", realIP),
					slog.String("method", method),
					slog.String("uri", uri),
					slog.Int("status", status),
					slog.Int("latency", int(latency)),
				)
			} else {
				logger.LogAttrs(context.Background(), slog.LevelError, "REQUEST_ERROR",
					slog.String("remote_ip", realIP),
					slog.String("method", method),
					slog.String("uri", uri),
					slog.Int("status", status),
					slog.Int("latency", int(latency)),
					slog.String("err", v.Error.Error()),
				)
			}
			return nil
		},
	}))

	e.Use(pwMiddleware.ReadOnly)
	e.Use(sessionMiddleware.Session())
	e.GET("/health", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{
			"status": "ok",
		})
	})
	e.GET("/ready", newReadyHandler(
		logger,
		func(ctx context.Context) error {
			if db == nil || db.DB == nil {
				return echo.NewHTTPError(http.StatusServiceUnavailable, "postgres not initialized")
			}
			return db.WithContext(ctx).Exec("SELECT 1").Error
		},
		func(ctx context.Context) error {
			if cacheStore == nil || cacheStore.Client == nil {
				return echo.NewHTTPError(http.StatusServiceUnavailable, "redis not initialized")
			}
			return cacheStore.Ping(ctx).Err()
		},
	))

	RegisterStaticFileRoutes(e, config)

	return e
}

// newReadyHandler 并行探测 PG 与 Redis（共享 3s 超时），原始驱动错误仅记录内部日志，
// 对外仅返回稳定状态码/键名（"ok" / "down"），防止内网地址或连接细节外泄（F20）。
func newReadyHandler(
	logger *log.Logger,
	pgPing func(context.Context) error,
	redisPing func(context.Context) error,
) echo.HandlerFunc {
	return func(c echo.Context) error {
		probeCtx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Second)
		defer cancel()

		var pgErr, redisErr error
		var g errgroup.Group
		g.Go(func() error {
			pgErr = pgPing(probeCtx)
			return nil
		})
		g.Go(func() error {
			redisErr = redisPing(probeCtx)
			return nil
		})
		_ = g.Wait()

		checks := map[string]string{
			"postgres": "ok",
			"redis":    "ok",
		}
		ready := true
		if pgErr != nil {
			checks["postgres"] = "down"
			ready = false
			if logger != nil {
				logger.Warn("readiness probe postgres failed", log.Error(pgErr))
			}
		}
		if redisErr != nil {
			checks["redis"] = "down"
			ready = false
			if logger != nil {
				logger.Warn("readiness probe redis failed", log.Error(redisErr))
			}
		}

		if !ready {
			return c.JSON(http.StatusServiceUnavailable, map[string]any{
				"status": "not_ready",
				"checks": checks,
			})
		}
		return c.JSON(http.StatusOK, map[string]any{
			"status": "ready",
			"checks": checks,
		})
	}
}

type MyBinder struct {
	echo.DefaultBinder
}

func (b *MyBinder) Bind(i interface{}, c echo.Context) (err error) {
	if err := b.BindPathParams(c, i); err != nil {
		return err
	}

	method := c.Request().Method
	if method == http.MethodGet || method == http.MethodDelete || method == http.MethodHead {
		if err = b.BindQueryParams(c, i); err != nil {
			return err
		}
		return nil
	}
	return b.BindBody(c, i)
}
