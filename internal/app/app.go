package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/config"
	"github.com/aristorechina/wxwebhook-core/internal/service"
	"github.com/aristorechina/wxwebhook-core/internal/store"
	"github.com/aristorechina/wxwebhook-core/internal/util"
	"github.com/aristorechina/wxwebhook-core/internal/wechat"
)

const defaultBotType = "3"

type App struct {
	Config  config.Config
	Store   *store.Store
	Client  *wechat.Client
	Sender  *wechat.Sender
	Pollers *service.PollerManager

	rootContext context.Context

	loginMu       sync.Mutex
	loginSessions map[string]*wechat.LoginSession
}

type SendRequest struct {
	AccountID    string `json:"account_id"`
	ToUserID     string `json:"to_user_id"`
	Text         string `json:"text"`
	ContextToken string `json:"context_token"`
	MediaURL     string `json:"media_url"`
	FileName     string `json:"file_name"`
}

func New(cfg config.Config, st *store.Store) *App {
	client := wechat.NewClient()
	return &App{
		Config:        cfg,
		Store:         st,
		Client:        client,
		Sender:        wechat.NewSender(client),
		Pollers:       service.NewPollerManager(st, client, cfg.DataDir),
		loginSessions: map[string]*wechat.LoginSession{},
	}
}

func (a *App) Start(ctx context.Context) error {
	a.rootContext = ctx
	if err := a.Store.DeleteExpiredSessions(); err != nil {
		return err
	}

	accounts, err := a.Store.ListAccounts()
	if err != nil {
		return err
	}
	if len(accounts) > 1 {
		if err := a.Store.ReplacePrimaryAccount(accounts[0]); err != nil {
			return err
		}
	}

	account, err := a.Store.GetPrimaryAccount()
	if err != nil {
		return err
	}
	if account != nil {
		// "停用接入" 逻辑已经废弃，旧数据如果被停用过，启动时统一恢复成启用。
		if !account.Enabled {
			if err := a.Store.SetAccountEnabled(account.AccountID, true); err != nil {
				return err
			}
			account, err = a.Store.GetPrimaryAccount()
			if err != nil {
				return err
			}
		}
		a.Pollers.EnsureAccount(ctx, *account)
	}
	return nil
}

func (a *App) Shutdown() {
	a.Pollers.StopAll()
}

func (a *App) CreateAdminSession(token string) (*store.AdminSession, string, error) {
	credential, err := a.Store.AuthenticateAdminToken(token)
	if err != nil {
		return nil, "", err
	}

	sessionToken := util.RandomBase64URL(32)
	expiresAt := time.Now().UTC().Add(a.Config.SessionTTL)
	if err := a.Store.CreateSession(credential.ID, sessionToken, expiresAt); err != nil {
		return nil, "", err
	}

	session, err := a.Store.GetSession(sessionToken)
	if err != nil {
		return nil, "", err
	}
	return session, sessionToken, nil
}

func (a *App) GetAdminSession(token string) (*store.AdminSession, error) {
	session, err := a.Store.GetSession(token)
	if err != nil || session == nil {
		return session, err
	}
	if session.ExpiresAt.Before(time.Now().UTC()) {
		_ = a.Store.DeleteSession(token)
		return nil, nil
	}
	_ = a.Store.TouchSession(token)
	return session, nil
}

func (a *App) DeleteAdminSession(token string) error {
	return a.Store.DeleteSession(token)
}

func (a *App) UpdateAdminToken(adminID int64, currentToken, newToken, keepToken string) (*store.AdminSession, error) {
	if _, err := a.Store.UpdateAdminToken(adminID, currentToken, newToken); err != nil {
		return nil, err
	}
	if err := a.Store.DeleteOtherSessions(adminID, keepToken); err != nil {
		return nil, err
	}
	return a.Store.GetSession(keepToken)
}

func (a *App) StartQRLogin(ctx context.Context, name, baseURL string) (*wechat.LoginSession, error) {
	current, err := a.Store.GetPrimaryAccount()
	if err != nil {
		return nil, err
	}
	if current != nil {
		return nil, errors.New("当前已经有微信登录状态，请先移除后再重新扫码")
	}

	if strings.TrimSpace(baseURL) == "" {
		baseURL = a.Config.DefaultBaseURL
	}

	result, err := a.Client.StartQRLogin(ctx, baseURL, defaultBotType)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(result.QRCodeImageURL) == "" {
		return nil, errors.New("微信没有返回可用的二维码内容")
	}

	session := &wechat.LoginSession{
		SessionKey: util.RandomBase64URL(18),
		QRCode:     result.QRCode,
		QRContent:  result.QRCodeImageURL,
		QRDataURL:  result.QRCodeImageURL,
		BaseURL:    baseURL,
		Name:       strings.TrimSpace(name),
		StartedAt:  time.Now().UTC(),
	}

	a.loginMu.Lock()
	a.loginSessions[session.SessionKey] = session
	a.loginMu.Unlock()
	return session, nil
}

func (a *App) WaitQRLogin(ctx context.Context, sessionKey string, timeout time.Duration) (map[string]any, error) {
	a.loginMu.Lock()
	session := a.loginSessions[sessionKey]
	a.loginMu.Unlock()
	if session == nil {
		return nil, errors.New("二维码会话不存在或已过期")
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pollCtx, cancel := context.WithTimeout(ctx, 70*time.Second)
		result, err := a.Client.WaitQRLogin(pollCtx, session.BaseURL, session.QRCode)
		cancel()
		if err != nil {
			if isTransientPollError(err) {
				continue
			}
			return nil, err
		}

		switch result.Status {
		case "wait", "scaned":
			time.Sleep(time.Second)
			continue
		case "expired":
			a.clearLoginSession(sessionKey)
			return map[string]any{
				"connected": false,
				"message":   "二维码已过期，请重新生成",
			}, nil
		case "confirmed":
			accountID := strings.TrimSpace(result.ILinkBotID)
			if accountID == "" || strings.TrimSpace(result.BotToken) == "" {
				return nil, errors.New("微信返回的登录数据不完整")
			}

			name := strings.TrimSpace(session.Name)
			if name == "" {
				name = accountID
			}

			a.Pollers.StopAll()

			account := store.WechatAccount{
				AccountID:  accountID,
				Name:       name,
				BaseURL:    coalesce(result.BaseURL, session.BaseURL, a.Config.DefaultBaseURL),
				CDNBaseURL: a.Config.DefaultCDNURL,
				BotToken:   result.BotToken,
				UserID:     result.ILinkUserID,
				Enabled:    true,
			}
			if err := a.Store.ReplacePrimaryAccount(account); err != nil {
				return nil, err
			}

			saved, err := a.Store.GetPrimaryAccount()
			if err != nil {
				return nil, err
			}
			if saved != nil {
				a.Pollers.EnsureAccount(a.rootContext, *saved)
			}

			a.clearLoginSession(sessionKey)
			return map[string]any{
				"connected":  true,
				"message":    "微信登录成功",
				"account_id": accountID,
			}, nil
		default:
			time.Sleep(time.Second)
		}
	}

	return map[string]any{
		"connected": false,
		"message":   "等待扫码超时",
	}, nil
}

func isTransientPollError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (a *App) clearLoginSession(sessionKey string) {
	a.loginMu.Lock()
	delete(a.loginSessions, sessionKey)
	a.loginMu.Unlock()
}

func (a *App) GetCurrentAccount() (*store.WechatAccount, error) {
	return a.Store.GetPrimaryAccount()
}

func (a *App) GetCurrentAccountView() (map[string]any, error) {
	account, err := a.Store.GetPrimaryAccount()
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, nil
	}

	return map[string]any{
		"id":              account.ID,
		"account_id":      account.AccountID,
		"name":            account.Name,
		"base_url":        account.BaseURL,
		"cdn_base_url":    account.CDNBaseURL,
		"user_id":         account.UserID,
		"enabled":         account.Enabled,
		"running":         a.Pollers.IsRunning(account.AccountID),
		"last_poll_at":    account.LastPollAt,
		"last_inbound_at": account.LastInboundAt,
		"last_error":      account.LastError,
		"created_at":      account.CreatedAt,
		"updated_at":      account.UpdatedAt,
	}, nil
}

func (a *App) ListAccounts() ([]map[string]any, error) {
	account, err := a.GetCurrentAccountView()
	if err != nil {
		return nil, err
	}
	if account == nil {
		return []map[string]any{}, nil
	}
	return []map[string]any{account}, nil
}

func (a *App) ListCurrentMessages(limit int) ([]store.MessageRecord, error) {
	account, err := a.Store.GetPrimaryAccount()
	if err != nil {
		return nil, err
	}
	if account == nil {
		return []store.MessageRecord{}, nil
	}
	records, err := a.Store.ListMessages(account.AccountID, limit)
	if err != nil {
		return nil, err
	}
	for index := range records {
		if records[index].MediaPath != "" {
			records[index].MediaURL = fmt.Sprintf("/api/messages/%d/media", records[index].ID)
		}
	}
	return records, nil
}

func (a *App) DeleteAccount(accountID string) error {
	account, err := a.resolveAccount(accountID)
	if err != nil {
		return err
	}
	if account == nil {
		return errors.New("微信登录状态不存在")
	}

	a.Pollers.StopAll()
	return a.Store.DeleteAccount(account.AccountID)
}

func (a *App) SendManagedMessage(ctx context.Context, req SendRequest) (map[string]any, error) {
	account, err := a.resolveAccount(req.AccountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, errors.New("当前没有已登录的微信账号")
	}
	if strings.TrimSpace(req.Text) == "" && strings.TrimSpace(req.MediaURL) == "" {
		return nil, errors.New("请至少提供文本内容或媒体 URL")
	}

	target := strings.TrimSpace(req.ToUserID)
	contextToken := strings.TrimSpace(req.ContextToken)

	var activeContact *store.Contact
	if target == "" || contextToken == "" {
		activeContact, err = a.Store.GetActiveContact(account.AccountID)
		if err != nil {
			return nil, err
		}
	}

	if target == "" {
		if activeContact == nil || strings.TrimSpace(activeContact.UserID) == "" {
			return nil, errors.New("请先手动给 Bot 发送一条消息才能继续")
		}
		target = strings.TrimSpace(activeContact.UserID)
	}

	if contextToken == "" {
		if activeContact != nil && strings.TrimSpace(activeContact.UserID) == target {
			contextToken = strings.TrimSpace(activeContact.ContextToken)
		}
		if contextToken == "" {
			contextToken, err = a.Store.GetContextToken(account.AccountID, target)
			if err != nil {
				return nil, err
			}
		}
	}
	if contextToken == "" {
		return nil, errors.New("请先手动给 Bot 发送一条消息才能继续")
	}

	messageID, err := a.Sender.Send(ctx, account.BaseURL, account.CDNBaseURL, account.BotToken, wechat.OutboundMessage{
		ToUserID:     target,
		ContextToken: contextToken,
		Text:         req.Text,
		MediaURL:     req.MediaURL,
		FileName:     req.FileName,
	})
	if err != nil {
		return nil, err
	}

	for _, record := range buildOutboundMessageRecords(account.AccountID, target, req, messageID) {
		if record.MediaURL != "" {
			mediaPath, fileName, contentType, err := service.CacheRemoteMedia(
				ctx,
				a.Config.DataDir,
				account.AccountID,
				record.MessageID,
				record.MediaURL,
				record.FileName,
				record.ContentType,
			)
			if err == nil && mediaPath != "" {
				record.MediaPath = mediaPath
				record.FileName = fileName
				record.ContentType = contentType
			}
		}
		_ = a.Store.SaveMessage(record)
	}

	return map[string]any{
		"to_user_id":    target,
		"message_id":    messageID,
		"context_token": contextToken,
	}, nil
}

func (a *App) CreateWebhook(name, accountID, defaultToUserID string, enabled bool) (*store.Webhook, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("Webhook 名称不能为空")
	}

	account, err := a.resolveAccount(accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, errors.New("请先登录一个微信账号")
	}

	webhook := store.Webhook{
		WebhookID:       util.RandomBase64URL(9),
		Name:            strings.TrimSpace(name),
		AccountID:       account.AccountID,
		DefaultToUserID: strings.TrimSpace(defaultToUserID),
		Secret:          util.RandomBase64URL(24),
		Enabled:         enabled,
	}
	if err := a.Store.CreateWebhook(webhook); err != nil {
		return nil, err
	}
	return a.Store.GetWebhook(webhook.WebhookID)
}

func (a *App) UpdateWebhook(webhook store.Webhook) error {
	existing, err := a.Store.GetWebhook(webhook.WebhookID)
	if err != nil {
		return err
	}
	if existing == nil {
		return errors.New("Webhook 不存在")
	}

	account, err := a.resolveAccount(webhook.AccountID)
	if err != nil {
		return err
	}
	if account == nil {
		return errors.New("请先登录一个微信账号")
	}

	webhook.AccountID = account.AccountID
	webhook.Secret = existing.Secret
	return a.Store.UpdateWebhook(webhook)
}

func (a *App) CallWebhook(ctx context.Context, webhookID, secret string, req SendRequest) (map[string]any, error) {
	webhook, err := a.Store.GetWebhook(webhookID)
	if err != nil {
		return nil, err
	}
	if webhook == nil || !webhook.Enabled {
		return nil, errors.New("Webhook 不存在或已禁用")
	}

	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(secret)), []byte(strings.TrimSpace(webhook.Secret))) != 1 {
		return nil, errors.New("Webhook 密钥错误")
	}

	target := strings.TrimSpace(req.ToUserID)
	if target == "" {
		target = strings.TrimSpace(webhook.DefaultToUserID)
	}

	result, err := a.SendManagedMessage(ctx, SendRequest{
		AccountID:    webhook.AccountID,
		ToUserID:     target,
		Text:         req.Text,
		ContextToken: req.ContextToken,
		MediaURL:     req.MediaURL,
		FileName:     req.FileName,
	})
	if err != nil {
		return nil, err
	}
	_ = a.Store.MarkWebhookUsed(webhookID)
	return result, nil
}

func (a *App) ValidateWebhookSecret(_ string, authHeader, secretHeader string) (string, error) {
	secret := strings.TrimSpace(secretHeader)
	if secret == "" && strings.HasPrefix(strings.TrimSpace(authHeader), "Bearer ") {
		secret = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(authHeader), "Bearer "))
	}
	if secret == "" {
		return "", fmt.Errorf("缺少 Webhook 密钥")
	}
	return secret, nil
}

func (a *App) resolveAccount(accountID string) (*store.WechatAccount, error) {
	current, err := a.Store.GetPrimaryAccount()
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, nil
	}

	requested := strings.TrimSpace(accountID)
	if requested == "" || requested == current.AccountID {
		return current, nil
	}

	return nil, errors.New("当前系统只支持一个微信账号，请使用当前已登录账号")
}

func coalesce(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func summarizeOutboundMessage(req SendRequest) (string, string) {
	text := strings.TrimSpace(req.Text)
	if strings.TrimSpace(req.MediaURL) == "" {
		return "text", text
	}

	mediaType := detectOutboundMediaType(req)
	fileName := strings.TrimSpace(req.FileName)
	attachmentLabel := "[附件]"

	switch mediaType {
	case "image":
		attachmentLabel = "[图片]"
	case "video":
		attachmentLabel = "[视频]"
	default:
		mediaType = "file"
		if fileName != "" {
			attachmentLabel = "[文件] " + fileName
		} else {
			attachmentLabel = "[文件]"
		}
	}

	if text != "" {
		return "mixed", text + "\n" + attachmentLabel
	}
	return mediaType, attachmentLabel
}

func detectOutboundMediaType(req SendRequest) string {
	candidate := strings.ToLower(strings.TrimSpace(req.FileName))
	if candidate == "" {
		candidate = strings.ToLower(strings.TrimSpace(req.MediaURL))
	}

	switch {
	case strings.HasSuffix(candidate, ".png"),
		strings.HasSuffix(candidate, ".jpg"),
		strings.HasSuffix(candidate, ".jpeg"),
		strings.HasSuffix(candidate, ".gif"),
		strings.HasSuffix(candidate, ".webp"),
		strings.HasSuffix(candidate, ".bmp"):
		return "image"
	case strings.HasSuffix(candidate, ".mp4"),
		strings.HasSuffix(candidate, ".mov"),
		strings.HasSuffix(candidate, ".avi"),
		strings.HasSuffix(candidate, ".mkv"),
		strings.HasSuffix(candidate, ".webm"):
		return "video"
	default:
		return "file"
	}
}

func buildOutboundMessageRecords(accountID, target string, req SendRequest, messageID string) []store.MessageRecord {
	now := time.Now().UTC()
	records := make([]store.MessageRecord, 0, 2)

	if text := strings.TrimSpace(req.Text); text != "" {
		records = append(records, store.MessageRecord{
			AccountID:   accountID,
			UserID:      target,
			Direction:   "outbound",
			MessageType: "text",
			Content:     text,
			CreatedAt:   now,
		})
	}

	if mediaURL := strings.TrimSpace(req.MediaURL); mediaURL != "" {
		mediaType := detectOutboundMediaType(req)
		fileName := resolveOutboundFileName(req)
		content := ""
		if mediaType == "file" || mediaType == "voice" {
			content = fileName
		}

		records = append(records, store.MessageRecord{
			AccountID:   accountID,
			UserID:      target,
			Direction:   "outbound",
			MessageType: mediaType,
			Content:     content,
			MessageID:   messageID,
			MediaURL:    mediaURL,
			FileName:    fileName,
			ContentType: detectOutboundContentType(req, fileName),
			CreatedAt:   now,
		})
	}

	return records
}

func resolveOutboundFileName(req SendRequest) string {
	if fileName := strings.TrimSpace(req.FileName); fileName != "" {
		return fileName
	}
	if parsed, err := url.Parse(strings.TrimSpace(req.MediaURL)); err == nil {
		name := strings.TrimSpace(path.Base(parsed.Path))
		if name != "" && name != "." && name != "/" {
			return name
		}
	}
	return ""
}

func detectOutboundContentType(req SendRequest, fileName string) string {
	candidate := fileName
	if candidate == "" {
		candidate = strings.TrimSpace(req.MediaURL)
	}
	if parsed, err := url.Parse(candidate); err == nil {
		candidate = parsed.Path
	}
	if byExt := strings.TrimSpace(mime.TypeByExtension(path.Ext(candidate))); byExt != "" {
		return strings.ToLower(byExt)
	}

	switch detectOutboundMediaType(req) {
	case "image":
		return "image/*"
	case "video":
		return "video/*"
	default:
		return "application/octet-stream"
	}
}
