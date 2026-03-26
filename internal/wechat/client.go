package wechat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const channelVersion = "2.0.1"

type Client struct {
	httpClient *http.Client
}

func NewClient() *Client {
	return &Client{
		httpClient: &http.Client{},
	}
}

func (c *Client) StartQRLogin(ctx context.Context, baseURL, botType string) (*QRCodeResponse, error) {
	base := ensureTrailingSlash(baseURL)
	u, err := url.Parse(base + "ilink/bot/get_bot_qrcode")
	if err != nil {
		return nil, err
	}
	query := u.Query()
	query.Set("bot_type", botType)
	u.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get_bot_qrcode failed: %s", string(body))
	}

	var result QRCodeResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) WaitQRLogin(ctx context.Context, baseURL, qrCode string) (*QRStatusResponse, error) {
	base := ensureTrailingSlash(baseURL)
	u, err := url.Parse(base + "ilink/bot/get_qrcode_status")
	if err != nil {
		return nil, err
	}
	query := u.Query()
	query.Set("qrcode", qrCode)
	u.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("iLink-App-ClientVersion", "1")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get_qrcode_status failed: %s", string(body))
	}

	var result QRStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) GetUpdates(ctx context.Context, baseURL, token, syncBuf string, timeout time.Duration) (*GetUpdatesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body := GetUpdatesRequest{
		GetUpdatesBuf: syncBuf,
		BaseInfo:      BaseInfo{ChannelVersion: channelVersion},
	}

	var result GetUpdatesResponse
	if err := c.postJSON(ctx, baseURL, "ilink/bot/getupdates", token, body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) SendMessage(ctx context.Context, baseURL, token string, message WeixinMessage) error {
	body := SendMessageRequest{
		Message:  message,
		BaseInfo: BaseInfo{ChannelVersion: channelVersion},
	}
	return c.postJSON(ctx, baseURL, "ilink/bot/sendmessage", token, body, nil)
}

func (c *Client) GetUploadURL(ctx context.Context, baseURL, token string, body GetUploadURLRequest) (*GetUploadURLResponse, error) {
	body.BaseInfo = BaseInfo{ChannelVersion: channelVersion}
	var result GetUploadURLResponse
	if err := c.postJSON(ctx, baseURL, "ilink/bot/getuploadurl", token, body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) UploadToCDN(ctx context.Context, cdnBaseURL, uploadParam, fileKey string, encrypted []byte) (string, error) {
	base := strings.TrimRight(cdnBaseURL, "/")
	u := fmt.Sprintf("%s/upload?encrypted_query_param=%s&filekey=%s", base, url.QueryEscape(uploadParam), url.QueryEscape(fileKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(encrypted))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("cdn upload failed: %s", string(body))
	}

	downloadParam := resp.Header.Get("x-encrypted-param")
	if downloadParam == "" {
		return "", fmt.Errorf("cdn upload response missing x-encrypted-param")
	}
	return downloadParam, nil
}

func (c *Client) postJSON(ctx context.Context, baseURL, endpoint, token string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ensureTrailingSlash(baseURL)+endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}

	for key, value := range buildHeaders(token, raw) {
		req.Header.Set(key, value)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: %s", endpoint, string(payload))
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return err
	}
	return nil
}

func buildHeaders(token string, body []byte) map[string]string {
	headers := map[string]string{
		"Content-Type":      "application/json",
		"AuthorizationType": "ilink_bot_token",
		"Content-Length":    strconv.Itoa(len(body)),
		"X-WECHAT-UIN":      randomWechatUIN(),
	}
	if strings.TrimSpace(token) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(token)
	}
	return headers
}

func randomWechatUIN() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	value := binary.BigEndian.Uint32(buf)
	return base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(value), 10)))
}

func ensureTrailingSlash(value string) string {
	if strings.HasSuffix(value, "/") {
		return value
	}
	return value + "/"
}
