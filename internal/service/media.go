package service

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/util"
	"github.com/aristorechina/wxwebhook-core/internal/wechat"
)

func buildCdnDownloadURL(cdnBaseURL, encryptedQueryParam string) string {
	base := strings.TrimRight(cdnBaseURL, "/")
	return fmt.Sprintf("%s/download?encrypted_query_param=%s", base, url.QueryEscape(encryptedQueryParam))
}

func downloadAndDecryptMedia(ctx context.Context, cdnBaseURL, encryptedQueryParam, aesKeyBase64 string) ([]byte, error) {
	encrypted, err := downloadMediaBytes(ctx, cdnBaseURL, encryptedQueryParam)
	if err != nil {
		return nil, err
	}
	key, err := parseMediaAESKey(aesKeyBase64)
	if err != nil {
		return nil, err
	}
	return decryptAESECB(encrypted, key)
}

func downloadMediaBytes(ctx context.Context, cdnBaseURL, encryptedQueryParam string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildCdnDownloadURL(cdnBaseURL, encryptedQueryParam), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("download media failed: %s", strings.TrimSpace(string(body)))
	}
	return io.ReadAll(resp.Body)
}

func parseMediaAESKey(aesKeyBase64 string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(aesKeyBase64))
	if err != nil {
		return nil, err
	}
	switch len(decoded) {
	case 16:
		return decoded, nil
	case 32:
		if isHexASCII(decoded) {
			return hex.DecodeString(string(decoded))
		}
	}
	return nil, fmt.Errorf("unsupported aes_key length %d", len(decoded))
}

func imageAESKeyBase64(item *wechat.ImageItem) string {
	if item == nil {
		return ""
	}
	if trimmed := strings.TrimSpace(item.AESKeyHex); trimmed != "" {
		raw, err := hex.DecodeString(trimmed)
		if err == nil {
			return base64.StdEncoding.EncodeToString(raw)
		}
	}
	if item.Media != nil {
		return strings.TrimSpace(item.Media.AESKey)
	}
	return ""
}

func isHexASCII(value []byte) bool {
	for _, ch := range value {
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') {
			continue
		}
		return false
	}
	return true
}

func decryptAESECB(input, key []byte) ([]byte, error) {
	if len(input) == 0 || len(input)%aes.BlockSize != 0 {
		return nil, errors.New("invalid ciphertext size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	output := make([]byte, len(input))
	for start := 0; start < len(input); start += aes.BlockSize {
		block.Decrypt(output[start:start+aes.BlockSize], input[start:start+aes.BlockSize])
	}
	return pkcs7Unpad(output, aes.BlockSize)
}

func pkcs7Unpad(input []byte, blockSize int) ([]byte, error) {
	if len(input) == 0 || len(input)%blockSize != 0 {
		return nil, errors.New("invalid pkcs7 padding size")
	}
	padding := int(input[len(input)-1])
	if padding <= 0 || padding > blockSize || padding > len(input) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for _, value := range input[len(input)-padding:] {
		if int(value) != padding {
			return nil, errors.New("invalid pkcs7 padding")
		}
	}
	return input[:len(input)-padding], nil
}

func saveInboundMedia(dataDir, accountID, messageID, preferredName, contentType string, payload []byte) (string, string, string, error) {
	relativeDir := filepath.Join("media", "messages", sanitizePathPart(accountID))
	absoluteDir := filepath.Join(dataDir, relativeDir)
	if err := os.MkdirAll(absoluteDir, 0o755); err != nil {
		return "", "", "", err
	}

	detectedType := resolveContentType(preferredName, contentType, payload)
	fileName := strings.TrimSpace(preferredName)
	if fileName == "" {
		fileName = buildStoredFileName(messageID, detectedType)
	} else {
		fileName = filepath.Base(fileName)
		if ext := strings.TrimSpace(filepath.Ext(fileName)); ext == "" {
			fileName += extensionFromContentType(detectedType)
		}
	}

	relativePath := filepath.Join(relativeDir, fmt.Sprintf("%d-%s-%s", time.Now().UnixMilli(), util.RandomHex(4), fileName))
	absolutePath := filepath.Join(dataDir, relativePath)
	if err := os.WriteFile(absolutePath, payload, 0o644); err != nil {
		return "", "", "", err
	}
	return filepath.ToSlash(relativePath), fileName, detectedType, nil
}

func CacheRemoteMedia(ctx context.Context, dataDir, accountID, messageID, mediaURL, preferredName, contentType string) (string, string, string, error) {
	trimmedURL := strings.TrimSpace(mediaURL)
	if !strings.HasPrefix(trimmedURL, "http://") && !strings.HasPrefix(trimmedURL, "https://") {
		return "", "", "", nil
	}

	safeURL, err := util.ValidateOutboundHTTPURL(trimmedURL)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid media_url: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, safeURL.String(), nil)
	if err != nil {
		return "", "", "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return "", "", "", fmt.Errorf("cache remote media failed: %s", strings.TrimSpace(string(body)))
	}

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", "", err
	}
	return saveInboundMedia(dataDir, accountID, messageID, preferredName, coalesceContentType(contentType, resp.Header.Get("Content-Type")), payload)
}

func buildStoredFileName(messageID, contentType string) string {
	base := "message"
	if strings.TrimSpace(messageID) != "" {
		base = messageID
	}
	return base + extensionFromContentType(contentType)
}

func sanitizePathPart(value string) string {
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_", "@", "_")
	return replacer.Replace(strings.TrimSpace(value))
}

func resolveContentType(fileName, explicit string, payload []byte) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return strings.ToLower(trimmed)
	}
	if byName := mime.TypeByExtension(strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))); byName != "" {
		return normalizeMIME(byName)
	}
	if len(payload) > 0 {
		return normalizeMIME(http.DetectContentType(payload))
	}
	return "application/octet-stream"
}

func normalizeMIME(value string) string {
	normalized, _, err := mime.ParseMediaType(value)
	if err == nil && strings.TrimSpace(normalized) != "" {
		return strings.ToLower(normalized)
	}
	return strings.ToLower(strings.TrimSpace(value))
}

func extensionFromContentType(contentType string) string {
	switch normalizeMIME(contentType) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	case "video/x-msvideo":
		return ".avi"
	case "video/x-matroska":
		return ".mkv"
	case "audio/mpeg":
		return ".mp3"
	case "audio/ogg":
		return ".ogg"
	case "audio/wav":
		return ".wav"
	case "audio/amr":
		return ".amr"
	case "audio/silk":
		return ".silk"
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/csv":
		return ".csv"
	case "application/zip":
		return ".zip"
	case "application/x-tar":
		return ".tar"
	case "application/gzip":
		return ".gz"
	default:
		return ".bin"
	}
}

func coalesceContentType(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func voiceContentType(item *wechat.VoiceItem) string {
	if item == nil {
		return "audio/silk"
	}
	switch item.EncodeType {
	case 5:
		return "audio/amr"
	case 6:
		return "audio/silk"
	case 7:
		return "audio/mpeg"
	case 8:
		return "audio/ogg"
	default:
		return "audio/silk"
	}
}

func compactMessageJSON(message wechat.WeixinMessage) string {
	raw, err := jsonMarshalNoEscape(message)
	if err != nil {
		return ""
	}
	return string(raw)
}

func jsonMarshalNoEscape(value any) ([]byte, error) {
	buffer := bytes.NewBuffer(nil)
	encoder := json.NewEncoder(buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buffer.Bytes()), nil
}
