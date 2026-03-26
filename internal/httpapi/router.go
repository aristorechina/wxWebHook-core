package httpapi

import (
	"context"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/app"
	"github.com/aristorechina/wxwebhook-core/internal/store"
	"github.com/aristorechina/wxwebhook-core/internal/util"
)

type API struct {
	app        *app.App
	loginMu    sync.Mutex
	loginState map[string]*loginAttempt
}

type loginAttempt struct {
	failureCount int
	firstFailed  time.Time
	lockedUntil  time.Time
}

const (
	loginFailureWindow = 15 * time.Minute
	loginLockDuration  = 15 * time.Minute
	loginMaxFailures   = 5
)

func New(application *app.App) http.Handler {
	api := &API{
		app:        application,
		loginState: make(map[string]*loginAttempt),
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", api.handleHealth)
	mux.HandleFunc("POST /api/auth/login", api.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", api.handleLogout)
	mux.Handle("GET /api/auth/session", api.withAuth(http.HandlerFunc(api.handleSession)))
	mux.Handle("POST /api/auth/account", api.withAuth(http.HandlerFunc(api.handleAccountUpdate)))

	mux.Handle("GET /api/system/summary", api.withAuth(http.HandlerFunc(api.handleSummary)))

	mux.Handle("GET /api/account", api.withAuth(http.HandlerFunc(api.handleAccount)))
	mux.Handle("POST /api/account/qr/start", api.withAuth(http.HandlerFunc(api.handleAccountQRStart)))
	mux.Handle("POST /api/account/qr/wait", api.withAuth(http.HandlerFunc(api.handleAccountQRWait)))
	mux.Handle("DELETE /api/account", api.withAuth(http.HandlerFunc(api.handleAccountDelete)))

	// Backward-compatible aliases for the previous multi-account API shape.
	mux.Handle("GET /api/accounts", api.withAuth(http.HandlerFunc(api.handleAccounts)))
	mux.Handle("POST /api/accounts/qr/start", api.withAuth(http.HandlerFunc(api.handleAccountQRStart)))
	mux.Handle("POST /api/accounts/qr/wait", api.withAuth(http.HandlerFunc(api.handleAccountQRWait)))
	mux.Handle("DELETE /api/accounts/{id}", api.withAuth(http.HandlerFunc(api.handleAccountDeleteByID)))

	mux.Handle("GET /api/contacts", api.withAuth(http.HandlerFunc(api.handleContacts)))
	mux.Handle("GET /api/messages", api.withAuth(http.HandlerFunc(api.handleMessages)))
	mux.Handle("GET /api/messages/{id}/media", api.withAuth(http.HandlerFunc(api.handleMessageMedia)))
	mux.Handle("GET /api/webhooks", api.withAuth(http.HandlerFunc(api.handleWebhooks)))
	mux.Handle("POST /api/webhooks", api.withAuth(http.HandlerFunc(api.handleWebhookCreate)))
	mux.Handle("PATCH /api/webhooks/{id}", api.withAuth(http.HandlerFunc(api.handleWebhookUpdate)))
	mux.Handle("DELETE /api/webhooks/{id}", api.withAuth(http.HandlerFunc(api.handleWebhookDelete)))

	mux.Handle("POST /api/messages/send", api.withAuth(http.HandlerFunc(api.handleManagedSend)))
	mux.HandleFunc("POST /hook/{id}/send", api.handleHookSend)

	return api.withCORS(mux)
}

func (api *API) handleHealth(w http.ResponseWriter, _ *http.Request) {
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"time":   time.Now().UTC(),
	})
}

func (api *API) handleLogin(w http.ResponseWriter, r *http.Request) {
	clientKey := requestClientKey(r)
	if api.isLoginLocked(clientKey) {
		util.WriteError(w, http.StatusTooManyRequests, "鐧诲綍灏濊瘯杩囧锛岃绋嶅悗鍐嶈瘯")
		return
	}

	var payload struct {
		Token string `json:"token"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	session, token, err := api.app.CreateAdminSession(payload.Token)
	if err != nil {
		api.registerLoginFailure(clientKey)
		util.WriteError(w, http.StatusUnauthorized, err.Error())
		return
	}

	api.clearLoginFailures(clientKey)
	api.writeSessionCookie(w, r, token)
	util.WriteJSON(w, http.StatusOK, map[string]any{"session": session})
}

func (api *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(api.app.Config.CookieName); err == nil && strings.TrimSpace(cookie.Value) != "" {
		_ = api.app.DeleteAdminSession(cookie.Value)
	}
	api.clearSessionCookie(w, r)
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (api *API) handleSession(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"session": session,
	})
}

func (api *API) handleAccountUpdate(w http.ResponseWriter, r *http.Request) {
	session, ok := sessionFromContext(r.Context())
	if !ok || session == nil {
		util.WriteError(w, http.StatusUnauthorized, "未登录")
		return
	}

	var payload struct {
		CurrentToken string `json:"current_token"`
		NewToken     string `json:"new_token"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	updatedSession, err := api.app.UpdateAdminToken(
		session.AdminID,
		payload.CurrentToken,
		payload.NewToken,
		session.Token,
	)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	util.WriteJSON(w, http.StatusOK, map[string]any{
		"session": updatedSession,
	})
}

func (api *API) handleSummary(w http.ResponseWriter, _ *http.Request) {
	summary, err := api.app.Store.Summary()
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"summary":          summary,
		"default_base_url": api.app.Config.DefaultBaseURL,
		"panel_origin":     api.app.Config.PanelOrigin,
	})
}

func (api *API) handleAccount(w http.ResponseWriter, _ *http.Request) {
	account, err := api.app.GetCurrentAccountView()
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"account": account})
}

func (api *API) handleAccounts(w http.ResponseWriter, _ *http.Request) {
	accounts, err := api.app.ListAccounts()
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

func (api *API) handleAccountQRStart(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	session, err := api.app.StartQRLogin(r.Context(), payload.Name, payload.BaseURL)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"login": session})
}

func (api *API) handleAccountQRWait(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		SessionKey string `json:"session_key"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	result, err := api.app.WaitQRLogin(r.Context(), payload.SessionKey, 3*time.Minute)
	if err != nil {
		util.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, result)
}

func (api *API) handleAccountDelete(w http.ResponseWriter, _ *http.Request) {
	if err := api.app.DeleteAccount(""); err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (api *API) handleAccountDeleteByID(w http.ResponseWriter, r *http.Request) {
	if err := api.app.DeleteAccount(r.PathValue("id")); err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (api *API) handleContacts(w http.ResponseWriter, r *http.Request) {
	contacts, err := api.app.Store.ListContacts(r.URL.Query().Get("account_id"))
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"contacts": contacts})
}

func (api *API) handleMessages(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 500 {
			limit = parsed
		}
	}

	messages, err := api.app.ListCurrentMessages(limit)
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"messages": messages})
}

func (api *API) handleMessageMedia(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		util.WriteError(w, http.StatusBadRequest, "消息不存在")
		return
	}

	account, err := api.app.Store.GetPrimaryAccount()
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if account == nil {
		util.WriteError(w, http.StatusNotFound, "消息不存在")
		return
	}

	message, err := api.app.Store.GetMessage(id)
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if message == nil || message.AccountID != account.AccountID || strings.TrimSpace(message.MediaPath) == "" {
		util.WriteError(w, http.StatusNotFound, "消息不存在")
		return
	}

	fullPath := filepath.Clean(filepath.Join(api.app.Config.DataDir, filepath.FromSlash(message.MediaPath)))
	rootPath := filepath.Clean(api.app.Config.DataDir)
	if !strings.HasPrefix(strings.ToLower(fullPath), strings.ToLower(rootPath+string(os.PathSeparator))) && !strings.EqualFold(fullPath, rootPath) {
		util.WriteError(w, http.StatusForbidden, "媒体路径无效")
		return
	}
	if _, err := os.Stat(fullPath); err != nil {
		util.WriteError(w, http.StatusNotFound, "媒体不存在")
		return
	}

	if strings.TrimSpace(message.ContentType) != "" {
		w.Header().Set("Content-Type", message.ContentType)
	}
	if strings.TrimSpace(message.FileName) != "" {
		if disposition := mime.FormatMediaType("inline", map[string]string{"filename": message.FileName}); disposition != "" {
			w.Header().Set("Content-Disposition", disposition)
		}
	}
	http.ServeFile(w, r, fullPath)
}

func (api *API) handleWebhooks(w http.ResponseWriter, _ *http.Request) {
	webhooks, err := api.app.Store.ListWebhooks()
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"webhooks": webhooks})
}

func (api *API) handleWebhookCreate(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name            string `json:"name"`
		AccountID       string `json:"account_id"`
		DefaultToUserID string `json:"default_to_user_id"`
		Enabled         bool   `json:"enabled"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	item, err := api.app.CreateWebhook(payload.Name, payload.AccountID, payload.DefaultToUserID, payload.Enabled)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"webhook": item})
}

func (api *API) handleWebhookUpdate(w http.ResponseWriter, r *http.Request) {
	existing, err := api.app.Store.GetWebhook(r.PathValue("id"))
	if err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing == nil {
		util.WriteError(w, http.StatusNotFound, "Webhook 不存在")
		return
	}

	var payload struct {
		Name            string `json:"name"`
		AccountID       string `json:"account_id"`
		DefaultToUserID string `json:"default_to_user_id"`
		Enabled         bool   `json:"enabled"`
	}
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	webhook := store.Webhook{
		WebhookID:       existing.WebhookID,
		Name:            payload.Name,
		AccountID:       payload.AccountID,
		DefaultToUserID: payload.DefaultToUserID,
		Enabled:         payload.Enabled,
	}
	if err := api.app.UpdateWebhook(webhook); err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated, _ := api.app.Store.GetWebhook(existing.WebhookID)
	util.WriteJSON(w, http.StatusOK, map[string]any{"webhook": updated})
}

func (api *API) handleWebhookDelete(w http.ResponseWriter, r *http.Request) {
	if err := api.app.Store.DeleteWebhook(r.PathValue("id")); err != nil {
		util.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (api *API) handleManagedSend(w http.ResponseWriter, r *http.Request) {
	var payload app.SendRequest
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	result, err := api.app.SendManagedMessage(r.Context(), payload)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, result)
}

func (api *API) handleHookSend(w http.ResponseWriter, r *http.Request) {
	var payload app.SendRequest
	if err := util.DecodeJSON(r, &payload); err != nil {
		util.WriteError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	secret, err := api.app.ValidateWebhookSecret(r.PathValue("id"), r.Header.Get("Authorization"), r.Header.Get("X-Webhook-Secret"))
	if err != nil {
		util.WriteError(w, http.StatusUnauthorized, err.Error())
		return
	}

	result, err := api.app.CallWebhook(r.Context(), r.PathValue("id"), secret, payload)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	util.WriteJSON(w, http.StatusOK, result)
}

type contextKey string

const sessionContextKey contextKey = "session"

func (api *API) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(api.app.Config.CookieName)
		if err != nil || strings.TrimSpace(cookie.Value) == "" {
			util.WriteError(w, http.StatusUnauthorized, "未登录")
			return
		}

		session, err := api.app.GetAdminSession(cookie.Value)
		if err != nil {
			util.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if session == nil {
			util.WriteError(w, http.StatusUnauthorized, "登录状态已失效")
			return
		}

		ctx := context.WithValue(r.Context(), sessionContextKey, session)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (api *API) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && origin == api.app.Config.PanelOrigin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Webhook-Secret")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (api *API) writeSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     api.app.Config.CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(api.app.Config.SessionTTL),
	})
}

func (api *API) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     api.app.Config.CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func sessionFromContext(ctx context.Context) (*store.AdminSession, bool) {
	session, ok := ctx.Value(sessionContextKey).(*store.AdminSession)
	return session, ok
}

func requestIsSecure(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(strings.ToLower(r.Header.Get("X-Forwarded-Proto")))
	return proto == "https"
}

func requestClientKey(r *http.Request) string {
	if r == nil {
		return ""
	}

	if forwardedFor := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwardedFor != "" {
		first := strings.TrimSpace(strings.Split(forwardedFor, ",")[0])
		if addr, err := netip.ParseAddr(first); err == nil {
			return addr.Unmap().String()
		}
	}

	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
			return addr.Unmap().String()
		}
	}

	return strings.TrimSpace(r.RemoteAddr)
}

func (api *API) isLoginLocked(clientKey string) bool {
	api.loginMu.Lock()
	defer api.loginMu.Unlock()

	entry, ok := api.loginState[clientKey]
	if !ok {
		return false
	}
	now := time.Now()
	if entry.lockedUntil.After(now) {
		return true
	}
	if entry.lockedUntil.IsZero() && entry.firstFailed.Add(loginFailureWindow).After(now) {
		return false
	}

	delete(api.loginState, clientKey)
	return false
}

func (api *API) registerLoginFailure(clientKey string) {
	now := time.Now()

	api.loginMu.Lock()
	defer api.loginMu.Unlock()

	entry, ok := api.loginState[clientKey]
	if !ok || entry.firstFailed.Add(loginFailureWindow).Before(now) {
		api.loginState[clientKey] = &loginAttempt{
			failureCount: 1,
			firstFailed:  now,
		}
		return
	}

	entry.failureCount++
	if entry.failureCount >= loginMaxFailures {
		entry.lockedUntil = now.Add(loginLockDuration)
	}
}

func (api *API) clearLoginFailures(clientKey string) {
	api.loginMu.Lock()
	defer api.loginMu.Unlock()
	delete(api.loginState, clientKey)
}
