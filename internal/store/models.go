package store

import "time"

type AdminCredential struct {
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type AdminSession struct {
	ID         int64     `json:"id"`
	AdminID    int64     `json:"admin_id"`
	Token      string    `json:"-"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	CreatedAt  time.Time `json:"created_at"`
}

type WechatAccount struct {
	ID            int64      `json:"id"`
	AccountID     string     `json:"account_id"`
	Name          string     `json:"name"`
	BaseURL       string     `json:"base_url"`
	CDNBaseURL    string     `json:"cdn_base_url"`
	BotToken      string     `json:"-"`
	UserID        string     `json:"user_id"`
	SyncBuf       string     `json:"-"`
	Enabled       bool       `json:"enabled"`
	LastPollAt    *time.Time `json:"last_poll_at"`
	LastInboundAt *time.Time `json:"last_inbound_at"`
	LastError     string     `json:"last_error"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type Contact struct {
	ID              int64      `json:"id"`
	AccountID       string     `json:"account_id"`
	UserID          string     `json:"user_id"`
	ContextToken    string     `json:"context_token"`
	LastMessageText string     `json:"last_message_text"`
	LastMessageAt   *time.Time `json:"last_message_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type MessageRecord struct {
	ID          int64     `json:"id"`
	AccountID   string    `json:"account_id"`
	UserID      string    `json:"user_id"`
	Direction   string    `json:"direction"`
	MessageType string    `json:"message_type"`
	Content     string    `json:"content"`
	MessageID   string    `json:"message_id"`
	MediaURL    string    `json:"media_url,omitempty"`
	MediaPath   string    `json:"media_path,omitempty"`
	FileName    string    `json:"file_name,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

type Webhook struct {
	ID              int64      `json:"id"`
	WebhookID       string     `json:"webhook_id"`
	Name            string     `json:"name"`
	AccountID       string     `json:"account_id"`
	DefaultToUserID string     `json:"default_to_user_id"`
	Secret          string     `json:"secret,omitempty"`
	Enabled         bool       `json:"enabled"`
	LastUsedAt      *time.Time `json:"last_used_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type SystemSummary struct {
	AccountCount int `json:"account_count"`
	ContactCount int `json:"contact_count"`
	WebhookCount int `json:"webhook_count"`
}
