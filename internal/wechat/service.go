package wechat

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/util"
)

type Sender struct {
	client *Client
}

func NewSender(client *Client) *Sender {
	return &Sender{client: client}
}

func (s *Sender) Send(ctx context.Context, accountBaseURL, accountCDNURL, token string, message OutboundMessage) (string, error) {
	if strings.TrimSpace(message.MediaURL) == "" {
		clientID := generateClientID()
		return clientID, s.client.SendMessage(ctx, accountBaseURL, token, buildTextMessage(message.ToUserID, message.ContextToken, message.Text, clientID))
	}

	uploaded, err := s.uploadRemoteMedia(ctx, accountBaseURL, accountCDNURL, token, message)
	if err != nil {
		return "", err
	}

	lastClientID := ""
	if strings.TrimSpace(message.Text) != "" {
		lastClientID = generateClientID()
		if err := s.client.SendMessage(ctx, accountBaseURL, token, buildTextMessage(message.ToUserID, message.ContextToken, message.Text, lastClientID)); err != nil {
			return "", err
		}
	}

	lastClientID = generateClientID()
	if err := s.client.SendMessage(ctx, accountBaseURL, token, buildMediaMessage(message.ToUserID, message.ContextToken, uploaded, lastClientID)); err != nil {
		return "", err
	}
	return lastClientID, nil
}

func buildTextMessage(toUserID, contextToken, text, clientID string) WeixinMessage {
	return WeixinMessage{
		FromUserID:   "",
		ToUserID:     toUserID,
		ClientID:     clientID,
		ContextToken: contextToken,
		MessageType:  MessageTypeBot,
		MessageState: MessageStateDone,
		ItemList: []MessageItem{
			{
				Type:     MessageItemText,
				TextItem: &TextItem{Text: text},
			},
		},
	}
}

func buildMediaMessage(toUserID, contextToken string, uploaded UploadedFile, clientID string) WeixinMessage {
	message := WeixinMessage{
		FromUserID:   "",
		ToUserID:     toUserID,
		ClientID:     clientID,
		ContextToken: contextToken,
		MessageType:  MessageTypeBot,
		MessageState: MessageStateDone,
	}

	encodedKey := encodeMediaAESKey(uploaded.AESKey)
	switch uploaded.MediaKind {
	case UploadMediaImage:
		message.ItemList = []MessageItem{{
			Type: MessageItemImage,
			ImageItem: &ImageItem{
				Media: &CDNMedia{
					EncryptQueryParam: uploaded.DownloadEncryptedParam,
					AESKey:            encodedKey,
					EncryptType:       1,
				},
				MidSize: uploaded.FileSizeCiphertext,
			},
		}}
	case UploadMediaVideo:
		message.ItemList = []MessageItem{{
			Type: MessageItemVideo,
			VideoItem: &VideoItem{
				Media: &CDNMedia{
					EncryptQueryParam: uploaded.DownloadEncryptedParam,
					AESKey:            encodedKey,
					EncryptType:       1,
				},
				VideoSize: uploaded.FileSizeCiphertext,
			},
		}}
	default:
		message.ItemList = []MessageItem{{
			Type: MessageItemFile,
			FileItem: &FileItem{
				Media: &CDNMedia{
					EncryptQueryParam: uploaded.DownloadEncryptedParam,
					AESKey:            encodedKey,
					EncryptType:       1,
				},
				FileName: uploaded.FileName,
				Length:   fmt.Sprintf("%d", uploaded.FileSize),
			},
		}}
	}
	return message
}

func encodeMediaAESKey(raw []byte) string {
	return base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(raw)))
}

func generateClientID() string {
	return fmt.Sprintf("openclaw-weixin:%d-%s", time.Now().UnixMilli(), util.RandomHex(4))
}

func (s *Sender) uploadRemoteMedia(ctx context.Context, accountBaseURL, accountCDNURL, token string, message OutboundMessage) (UploadedFile, error) {
	safeURL, err := util.ValidateOutboundHTTPURL(message.MediaURL)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("invalid media_url: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, safeURL.String(), nil)
	if err != nil {
		return UploadedFile{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return UploadedFile{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return UploadedFile{}, fmt.Errorf("download media failed: %s", string(body))
	}

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return UploadedFile{}, err
	}

	mediaKind, fileName := detectMedia(resp.Header.Get("Content-Type"), message.MediaURL, message.FileName)
	fileKey := util.RandomHex(16)
	aesKey := make([]byte, 16)
	if _, err := rand.Read(aesKey); err != nil {
		return UploadedFile{}, err
	}
	rawMD5 := md5.Sum(payload)

	uploadURLResp, err := s.client.GetUploadURL(ctx, accountBaseURL, token, GetUploadURLRequest{
		FileKey:     fileKey,
		MediaType:   mediaKind,
		ToUserID:    message.ToUserID,
		RawSize:     len(payload),
		RawFileMD5:  hex.EncodeToString(rawMD5[:]),
		FileSize:    cipherSize(len(payload)),
		NoNeedThumb: true,
		AESKey:      hex.EncodeToString(aesKey),
	})
	if err != nil {
		return UploadedFile{}, err
	}

	encrypted := encryptAESECB(payload, aesKey)
	downloadParam, err := s.client.UploadToCDN(ctx, accountCDNURL, uploadURLResp.UploadParam, fileKey, encrypted)
	if err != nil {
		return UploadedFile{}, err
	}

	return UploadedFile{
		FileKey:                fileKey,
		DownloadEncryptedParam: downloadParam,
		AESKey:                 aesKey,
		FileSize:               len(payload),
		FileSizeCiphertext:     len(encrypted),
		FileName:               fileName,
		MediaKind:              mediaKind,
	}, nil
}

func detectMedia(contentType, mediaURL, overrideName string) (int, string) {
	fileName := strings.TrimSpace(overrideName)
	if fileName == "" {
		if parsed, err := url.Parse(mediaURL); err == nil {
			fileName = path.Base(parsed.Path)
		}
	}
	if fileName == "" || fileName == "." || fileName == "/" {
		fileName = "attachment"
	}

	contentType = strings.ToLower(contentType)
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return UploadMediaImage, fileName
	case strings.HasPrefix(contentType, "video/"):
		return UploadMediaVideo, fileName
	default:
		return UploadMediaFile, fileName
	}
}

type LoginSession struct {
	SessionKey string    `json:"session_key"`
	QRCode     string    `json:"-"`
	QRContent  string    `json:"qr_content"`
	QRDataURL  string    `json:"qr_data_url"`
	BaseURL    string    `json:"base_url"`
	Name       string    `json:"name"`
	StartedAt  time.Time `json:"started_at"`
}
