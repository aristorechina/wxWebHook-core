package service

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/store"
	"github.com/aristorechina/wxwebhook-core/internal/wechat"
)

type PollerManager struct {
	store   *store.Store
	client  *wechat.Client
	dataDir string

	mu      sync.RWMutex
	cancels map[string]context.CancelFunc
}

func NewPollerManager(st *store.Store, client *wechat.Client, dataDir string) *PollerManager {
	return &PollerManager{
		store:   st,
		client:  client,
		dataDir: dataDir,
		cancels: map[string]context.CancelFunc{},
	}
}

func (m *PollerManager) StartAll(ctx context.Context, accounts []store.WechatAccount) {
	for _, account := range accounts {
		m.EnsureAccount(ctx, account)
	}
}

func (m *PollerManager) EnsureAccount(ctx context.Context, account store.WechatAccount) {
	m.StopAccount(account.AccountID)
	if !account.Enabled || strings.TrimSpace(account.BotToken) == "" {
		return
	}

	workerCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.cancels[account.AccountID] = cancel
	m.mu.Unlock()

	go m.run(workerCtx, account)
}

func (m *PollerManager) StopAccount(accountID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.cancels[accountID]; ok {
		cancel()
		delete(m.cancels, accountID)
	}
}

func (m *PollerManager) IsRunning(accountID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.cancels[accountID]
	return ok
}

func (m *PollerManager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, cancel := range m.cancels {
		cancel()
		delete(m.cancels, key)
	}
}

func (m *PollerManager) run(ctx context.Context, account store.WechatAccount) {
	syncBuf := account.SyncBuf
	timeout := 35 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		now := time.Now().UTC()
		resp, err := m.client.GetUpdates(ctx, account.BaseURL, account.BotToken, syncBuf, timeout)
		if err != nil {
			_ = m.store.UpdateAccountRuntime(account.AccountID, syncBuf, &now, nil, err.Error())
			if !sleepContext(ctx, 5*time.Second) {
				return
			}
			continue
		}

		if resp.LongPollingTimeoutMS > 0 {
			timeout = time.Duration(resp.LongPollingTimeoutMS) * time.Millisecond
		}

		if resp.ErrCode == wechat.SessionExpiredErrCode || resp.Ret == wechat.SessionExpiredErrCode {
			_ = m.store.UpdateAccountRuntime(account.AccountID, syncBuf, &now, nil, "微信会话已过期，请重新扫码登录")
			if !sleepContext(ctx, time.Hour) {
				return
			}
			continue
		}

		if resp.Ret != 0 || resp.ErrCode != 0 {
			errText := resp.ErrMsg
			if errText == "" {
				errText = "微信轮询返回异常"
			}
			_ = m.store.UpdateAccountRuntime(account.AccountID, syncBuf, &now, nil, errText)
			if !sleepContext(ctx, 5*time.Second) {
				return
			}
			continue
		}

		if strings.TrimSpace(resp.GetUpdatesBuf) != "" {
			syncBuf = resp.GetUpdatesBuf
		}

		var lastInbound *time.Time
		for _, message := range resp.Messages {
			if strings.TrimSpace(message.FromUserID) == "" {
				continue
			}
			messageAt := now
			if message.CreateTimeMS > 0 {
				messageAt = time.UnixMilli(message.CreateTimeMS).UTC()
			}

			record := m.buildInboundMessageRecord(ctx, account, message, messageAt)
			_ = m.store.SaveMessage(record)

			lastMessageText := strings.TrimSpace(record.Content)
			if lastMessageText == "" {
				lastMessageText = strings.TrimSpace(record.FileName)
			}
			if strings.TrimSpace(message.ContextToken) != "" {
				if err := m.store.SaveContact(account.AccountID, message.FromUserID, message.ContextToken, lastMessageText, messageAt); err == nil {
					lastInbound = &messageAt
				}
			}
		}

		_ = m.store.UpdateAccountRuntime(account.AccountID, syncBuf, &now, lastInbound, "")
	}
}

func extractText(message wechat.WeixinMessage) string {
	for _, item := range message.ItemList {
		if item.Type == wechat.MessageItemText && item.TextItem != nil {
			return item.TextItem.Text
		}
	}
	return ""
}

func (m *PollerManager) buildInboundMessageRecord(ctx context.Context, account store.WechatAccount, message wechat.WeixinMessage, messageAt time.Time) store.MessageRecord {
	record := store.MessageRecord{
		AccountID: account.AccountID,
		UserID:    message.FromUserID,
		Direction: "inbound",
		MessageID: formatMessageID(message.MessageID),
		CreatedAt: messageAt,
	}

	text := strings.TrimSpace(extractText(message))
	if text != "" {
		record.MessageType = "text"
		record.Content = text
		return record
	}

	for _, item := range message.ItemList {
		switch item.Type {
		case wechat.MessageItemImage:
			record.MessageType = "image"
			if item.ImageItem != nil {
				record.MediaURL = strings.TrimSpace(item.ImageItem.URL)
				aesKeyBase64 := imageAESKeyBase64(item.ImageItem)
				if item.ImageItem.Media != nil &&
					strings.TrimSpace(item.ImageItem.Media.EncryptQueryParam) != "" &&
					aesKeyBase64 != "" {
					payload, err := downloadAndDecryptMedia(ctx, account.CDNBaseURL, item.ImageItem.Media.EncryptQueryParam, aesKeyBase64)
					if err == nil {
						mediaPath, fileName, contentType, err := saveInboundMedia(m.dataDir, account.AccountID, record.MessageID, "", "", payload)
						if err == nil {
							record.MediaPath = mediaPath
							record.FileName = fileName
							record.ContentType = contentType
						}
					}
				}
			}
			return record
		case wechat.MessageItemVoice:
			record.MessageType = "voice"
			if item.VoiceItem != nil {
				record.Content = strings.TrimSpace(item.VoiceItem.Text)
				if item.VoiceItem.Media != nil &&
					strings.TrimSpace(item.VoiceItem.Media.EncryptQueryParam) != "" &&
					strings.TrimSpace(item.VoiceItem.Media.AESKey) != "" {
					payload, err := downloadAndDecryptMedia(ctx, account.CDNBaseURL, item.VoiceItem.Media.EncryptQueryParam, item.VoiceItem.Media.AESKey)
					if err == nil {
						mediaPath, fileName, contentType, err := saveInboundMedia(m.dataDir, account.AccountID, record.MessageID, "", voiceContentType(item.VoiceItem), payload)
						if err == nil {
							record.MediaPath = mediaPath
							record.FileName = fileName
							record.ContentType = contentType
							if record.Content == "" {
								record.Content = fileName
							}
						}
					}
				}
			}
			if record.Content == "" && record.MediaPath == "" {
				record.Content = compactMessageJSON(message)
			}
			return record
		case wechat.MessageItemVideo:
			record.MessageType = "video"
			if item.VideoItem != nil && item.VideoItem.Media != nil &&
				strings.TrimSpace(item.VideoItem.Media.EncryptQueryParam) != "" &&
				strings.TrimSpace(item.VideoItem.Media.AESKey) != "" {
				payload, err := downloadAndDecryptMedia(ctx, account.CDNBaseURL, item.VideoItem.Media.EncryptQueryParam, item.VideoItem.Media.AESKey)
				if err == nil {
					mediaPath, fileName, contentType, err := saveInboundMedia(m.dataDir, account.AccountID, record.MessageID, "", "video/mp4", payload)
					if err == nil {
						record.MediaPath = mediaPath
						record.FileName = fileName
						record.ContentType = contentType
					}
				}
			}
			return record
		case wechat.MessageItemFile:
			record.MessageType = "file"
			if item.FileItem != nil {
				record.FileName = strings.TrimSpace(item.FileItem.FileName)
				record.Content = record.FileName
				if item.FileItem.Media != nil &&
					strings.TrimSpace(item.FileItem.Media.EncryptQueryParam) != "" &&
					strings.TrimSpace(item.FileItem.Media.AESKey) != "" {
					payload, err := downloadAndDecryptMedia(ctx, account.CDNBaseURL, item.FileItem.Media.EncryptQueryParam, item.FileItem.Media.AESKey)
					if err == nil {
						mediaPath, fileName, contentType, err := saveInboundMedia(m.dataDir, account.AccountID, record.MessageID, record.FileName, "", payload)
						if err == nil {
							record.MediaPath = mediaPath
							record.FileName = fileName
							record.ContentType = contentType
							if record.Content == "" {
								record.Content = fileName
							}
						}
					}
				}
			}
			return record
		}
	}

	record.MessageType = "unknown"
	record.Content = compactMessageJSON(message)
	return record
}

func formatMessageID(value int64) string {
	if value <= 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
