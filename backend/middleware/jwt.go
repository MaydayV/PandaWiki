package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	echoMiddleware "github.com/labstack/echo-jwt/v4"
	"github.com/labstack/echo/v4"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/repo/pg"
)

const (
	// maxNonMultipartBodyProbeBytes 限制非 multipart 请求在鉴权阶段读入内存的最大 JSON 体积（32 MiB）：
	// 足够容纳单篇超大 Markdown/HTML 正文保存，同时避免全局 1000M BodyLimit 被恶意大 JSON 瞬间打爆内存。
	maxNonMultipartBodyProbeBytes = 32 << 20
	authorizedKBIDContextKey      = "authorized_kb_id"
)

var (
	ErrRequestBodyTooLarge = errors.New("request body exceeds maximum allowed size")
	ErrConflictingKBID     = errors.New("conflicting kb_id between query and body")
	ErrInvalidRequestBody  = errors.New("invalid json request body")
)

// AuthorizedKBID 返回 ValidateKBUserPerm 中间件已鉴权通过的 kb_id。
func AuthorizedKBID(c echo.Context) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Get(authorizedKBIDContextKey).(string); ok {
		return v
	}
	return ""
}

func isKnowledgeBaseDetailPath(path string) bool {
	return strings.TrimRight(path, "/") == "/api/v1/knowledge_base/detail"
}

type JWTMiddleware struct {
	config         *config.Config
	jwtMiddleware  echo.MiddlewareFunc
	logger         *log.Logger
	userAccessRepo *pg.UserAccessRepository
	apiTokenRepo   *pg.APITokenRepo
}

func NewJWTMiddleware(config *config.Config, logger *log.Logger, userAccessRepo *pg.UserAccessRepository, apiTokenRepo *pg.APITokenRepo) *JWTMiddleware {
	jwtMiddleware := echoMiddleware.WithConfig(echoMiddleware.Config{
		SigningKey: []byte(config.Auth.JWT.Secret),
		ErrorHandler: func(c echo.Context, err error) error {
			logger.Error("jwt auth failed", log.Error(err))
			return c.JSON(http.StatusUnauthorized, domain.PWResponse{
				Success: false,
				Message: "Unauthorized",
			})
		},
	})
	return &JWTMiddleware{
		config:         config,
		jwtMiddleware:  jwtMiddleware,
		logger:         logger.WithModule("middleware.jwt"),
		userAccessRepo: userAccessRepo,
		apiTokenRepo:   apiTokenRepo,
	}
}

func (m *JWTMiddleware) Authorize(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		authHeader := c.Request().Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			token := strings.TrimPrefix(authHeader, "Bearer ")

			if !strings.Contains(token, ".") {
				return m.validateAPIToken(c, token, next)
			}
		}

		return m.jwtMiddleware(func(c echo.Context) error {
			if userID, ok := m.MustGetUserID(c); ok {
				ctx := context.WithValue(c.Request().Context(), domain.CtxAuthInfoKey, &domain.CtxAuthInfo{
					IsToken:    false,
					Permission: consts.UserKBPermissionNull,
					UserId:     userID,
				})

				req := c.Request().WithContext(ctx)
				c.SetRequest(req)

				m.userAccessRepo.UpdateAccessTime(userID)
			}
			return next(c)
		})(c)
	}
}

// validateAPIToken validates API token and sets user context
func (m *JWTMiddleware) validateAPIToken(c echo.Context, token string, next echo.HandlerFunc) error {
	if m.apiTokenRepo == nil {
		m.logger.Debug("API token repository not available")
		return c.JSON(http.StatusUnauthorized, domain.PWResponse{
			Success: false,
			Message: "Unauthorized",
		})
	}

	apiToken, err := m.apiTokenRepo.GetByTokenWithCache(c.Request().Context(), token)
	if err != nil || apiToken == nil {
		m.logger.Error("failed to get API token", log.Error(err))
		return c.JSON(http.StatusUnauthorized, domain.PWResponse{
			Success: false,
			Message: "Unauthorized",
		})
	}

	ctx := context.WithValue(c.Request().Context(), domain.CtxAuthInfoKey, &domain.CtxAuthInfo{
		IsToken:    true,
		Permission: apiToken.Permission,
		UserId:     apiToken.UserID,
		KBId:       apiToken.KbId,
	})

	req := c.Request().WithContext(ctx)
	c.SetRequest(req)

	return next(c)
}

func (m *JWTMiddleware) ValidateUserRole(role consts.UserRole) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			authInfo := domain.GetAuthInfoFromCtx(c.Request().Context())
			if authInfo == nil {
				return c.JSON(http.StatusUnauthorized, domain.PWResponse{
					Success: false,
					Message: "Unauthorized",
				})
			}

			if authInfo.IsToken {
				// token 视为普通用户 没有管理员相关权限
				if role == consts.UserRoleAdmin {
					return c.JSON(http.StatusUnauthorized, domain.PWResponse{
						Success: false,
						Message: "token not support admin role",
					})
				}
			} else {
				valid, err := m.userAccessRepo.ValidateRole(authInfo.UserId, role)

				if err != nil || !valid {
					m.logger.Error("ValidateRole check", log.Any("user_id", authInfo.UserId), log.Any("valid", valid))
					return c.JSON(http.StatusForbidden, domain.PWResponse{
						Success: false,
						Message: "StatusForbidden ValidateRole",
					})
				}
			}

			return next(c)
		}
	}
}

func (m *JWTMiddleware) ValidateKBUserPerm(perm consts.UserKBPermission) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			authInfo := domain.GetAuthInfoFromCtx(c.Request().Context())
			if authInfo == nil {
				return c.JSON(http.StatusUnauthorized, domain.PWResponse{
					Success: false,
					Message: "Unauthorized",
				})
			}

			kbId, err := GetKbID(c)
			if err != nil {
				if errors.Is(err, ErrRequestBodyTooLarge) {
					return c.JSON(http.StatusRequestEntityTooLarge, domain.PWResponse{
						Success: false,
						Message: "Request body too large",
					})
				}
				if errors.Is(err, ErrConflictingKBID) {
					return c.JSON(http.StatusBadRequest, domain.PWResponse{
						Success: false,
						Message: "Conflicting kb_id in query and body",
					})
				}
				return c.JSON(http.StatusBadRequest, domain.PWResponse{
					Success: false,
					Message: "Invalid request body",
				})
			}

			if authInfo.IsToken {

				if authInfo.KBId != kbId {
					m.logger.Error("ValidateKBUserPerm ValidateTokenKBPerm kbId", "authInfo.KBId", authInfo.KBId, "kbId", kbId)
					return c.JSON(http.StatusForbidden, domain.PWResponse{
						Success: false,
						Message: "Unauthorized ValidateTokenKBPerm kbId",
					})
				}

				if perm == consts.UserKBPermissionNotNull {
					if authInfo.Permission == consts.UserKBPermissionNull {
						return c.JSON(http.StatusForbidden, domain.PWResponse{
							Success: false,
							Message: "Unauthorized ValidateTokenKBPerm",
						})
					}
				} else if authInfo.Permission != consts.UserKBPermissionFullControl && authInfo.Permission != perm {
					return c.JSON(http.StatusForbidden, domain.PWResponse{
						Success: false,
						Message: "Unauthorized ValidateTokenKBPerm",
					})
				}
			} else {
				// 正常用户请求
				valid, err := m.userAccessRepo.ValidateKBPerm(kbId, authInfo.UserId, perm)
				if err != nil || !valid {
					if err != nil {
						m.logger.Error("ValidateKBUserPerm ValidateKBPerm failed", log.Error(err))
					} else {
						m.logger.Info("ValidateKBUserPerm ValidateKBPerm failed", log.String("kb_id", kbId), log.String("user_id", authInfo.UserId))
					}
					return c.JSON(http.StatusForbidden, domain.PWResponse{
						Success: false,
						Message: "Unauthorized ValidateKBPerm",
					})
				}
			}

			c.Set(authorizedKBIDContextKey, kbId)
			return next(c)
		}
	}
}

func (m *JWTMiddleware) ValidateLicenseEdition(needEditions ...consts.LicenseEdition) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {

			edition, ok := c.Get("edition").(consts.LicenseEdition)
			if !ok {
				return c.JSON(http.StatusForbidden, domain.PWResponse{
					Success: false,
					Message: "Unauthorized ValidateLicenseEdition",
				})
			}

			if !slices.Contains(needEditions, edition) {
				return c.JSON(http.StatusForbidden, domain.PWResponse{
					Success: false,
					Message: "Unauthorized ValidateLicenseEdition",
				})
			}

			return next(c)
		}
	}
}

func (m *JWTMiddleware) MustGetUserID(c echo.Context) (string, bool) {
	user, ok := c.Get("user").(*jwt.Token)
	if !ok || user == nil {
		return "", false
	}
	claims, ok := user.Claims.(jwt.MapClaims)
	if !ok {
		return "", false
	}
	id, ok := claims["id"].(string)
	return id, ok
}

func GetKbID(c echo.Context) (string, error) {
	isKBDetail := isKnowledgeBaseDetailPath(c.Request().URL.Path)

	switch c.Request().Method {
	case http.MethodGet, http.MethodDelete:
		queryID := strings.TrimSpace(c.QueryParam("id"))
		queryKBID := strings.TrimSpace(c.QueryParam("kb_id"))
		if isKBDetail {
			if queryID != "" && queryKBID != "" && queryID != queryKBID {
				return "", ErrConflictingKBID
			}
			if queryID != "" {
				return queryID, nil
			}
			return queryKBID, nil
		}
		return queryKBID, nil

	case http.MethodPost, http.MethodPatch, http.MethodPut:

		// multipart 表单（如文件上传）不是 JSON，走 FormValue 提取 kb_id，
		// 否则 ValidateKBUserPerm 拿不到 kbId
		if strings.HasPrefix(c.Request().Header.Get(echo.HeaderContentType), echo.MIMEMultipartForm) {
			return strings.TrimSpace(c.FormValue("kb_id")), nil
		}

		bodyBytes, err := io.ReadAll(io.LimitReader(c.Request().Body, maxNonMultipartBodyProbeBytes+1))
		if err != nil {
			return "", err
		}
		if int64(len(bodyBytes)) > maxNonMultipartBodyProbeBytes {
			return "", ErrRequestBodyTooLarge
		}

		c.Request().Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

		// 轻量 struct 解析替代 map[string]interface{}：写请求 body 可能很大
		// （如 node 正文保存），避免每个请求的 map 分配与 interface 装箱开销。
		// 非空 body 若 JSON 解码失败必须直接拒绝，严禁退回 query 参数放行。
		var probe struct {
			ID   string `json:"id"`
			KbID string `json:"kb_id"`
		}
		var bodyKBID string
		if len(bytes.TrimSpace(bodyBytes)) > 0 {
			if err := json.Unmarshal(bodyBytes, &probe); err != nil {
				return "", ErrInvalidRequestBody
			}
			probeID := strings.TrimSpace(probe.ID)
			probeKBID := strings.TrimSpace(probe.KbID)
			if isKBDetail {
				if probeID != "" && probeKBID != "" && probeID != probeKBID {
					return "", ErrConflictingKBID
				}
				if probeID != "" {
					bodyKBID = probeID
				} else {
					bodyKBID = probeKBID
				}
			} else {
				// 除 /api/v1/knowledge_base/detail 外，其余子路由一律只认 kb_id，
				// 避免携带 {"id":"attacker_kb","kb_id":"victim_kb"} 绕过鉴权。
				bodyKBID = probeKBID
			}
		}

		queryKBID := strings.TrimSpace(c.QueryParam("kb_id"))
		if isKBDetail && queryKBID == "" {
			queryKBID = strings.TrimSpace(c.QueryParam("id"))
		}
		if bodyKBID != "" && queryKBID != "" && bodyKBID != queryKBID {
			return "", ErrConflictingKBID
		}
		if bodyKBID != "" {
			return bodyKBID, nil
		}
		if queryKBID != "" {
			return queryKBID, nil
		}
		return "", nil
	default:
		return "", nil
	}
}
