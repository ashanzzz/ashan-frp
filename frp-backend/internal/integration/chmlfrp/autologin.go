package chmlfrp

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"ashan-frp/internal/domain"
)

// AutoLoginCredentials are the QZhua account credentials used to complete the
// OAuth device flow without a human. ChmlFrp access tokens are short-lived
// (~15-20 min) and the refresh token can be revoked or already rotated (that is
// exactly how the multi-day frp outage started), so the control plane must be
// able to re-authorize itself.
type AutoLoginCredentials struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	TOTPSecret string `json:"totp_secret"`
}

func (c AutoLoginCredentials) complete() bool {
	return strings.TrimSpace(c.Username) != "" && strings.TrimSpace(c.Password) != ""
}

const (
	qzhuaLoginPage      = "https://account.qzhua.net/login?continue=%2Fconsole"
	qzhuaCSRFEndpoint   = QZhuaAPIBase + "/api/auth/csrf"
	qzhuaLoginEndpoint  = QZhuaAPIBase + "/login"
	qzhuaMFAEndpoint    = QZhuaAPIBase + "/api/auth/mfa/verify"
	qzhuaDeviceVerify   = QZhuaAPIBase + "/oauth-device-verify"
	qzhuaDeviceConsent  = QZhuaAPIBase + "/oauth2/device_verification"
	qzhuaContinueTarget = "/console"
	// Any non-empty fingerprint is accepted by the server; the field only feeds
	// its device-trust heuristics.
	qzhuaDeviceFingerprint = "TW96aWxsYS81LjAgKFgxMTsgTGludXggeDg2XzY0KSBBcHBsZVdlYktpdC81MzcuMzY="
)

var (
	qzhuaCSRFRe   = regexp.MustCompile(`("token"\s*:\s*")([A-Za-z0-9_\-]+)`)
	qzhuaClientID = regexp.MustCompile(`name="client_id"\s+value="([^"]+)"`)
	qzhuaScopeRe  = regexp.MustCompile(`name="scope"\s+value="([^"]+)"`)
)

// qzhuaSession is a cookie-jar backed client for the QZhua account service.
// Redirects are never followed so each step can verify its own 302 target.
type qzhuaSession struct {
	http *http.Client
}

func newQzhuaSession() (*qzhuaSession, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &qzhuaSession{http: &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

type qzhuaResponse struct {
	status   int
	location string
	body     string
}

func (s *qzhuaSession) do(method, endpoint string, form url.Values, jsonBody any, csrf string) (*qzhuaResponse, error) {
	var reader io.Reader
	contentType := ""
	switch {
	case form != nil:
		reader = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	case jsonBody != nil:
		raw, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(raw))
		contentType = "application/json"
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AshanFRP/1.0")
	req.Header.Set("Accept", "text/html,application/json,*/*")
	req.Header.Set("Origin", "https://account.qzhua.net")
	req.Header.Set("Referer", qzhuaLoginPage)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if csrf != "" {
		req.Header.Set("X-XSRF-TOKEN", csrf)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return &qzhuaResponse{
		status:   resp.StatusCode,
		location: resp.Header.Get("Location"),
		body:     string(body),
	}, nil
}

// csrf fetches a fresh CSRF token and the matching cookie.
func (s *qzhuaSession) csrf() (string, error) {
	resp, err := s.do(http.MethodGet, qzhuaCSRFEndpoint, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("qzhua csrf: %w", err)
	}
	if resp.status != http.StatusOK {
		return "", fmt.Errorf("qzhua csrf: unexpected status %d", resp.status)
	}
	m := qzhuaCSRFRe.FindStringSubmatch(resp.body)
	if len(m) < 3 {
		return "", fmt.Errorf("qzhua csrf: token missing in response")
	}
	return m[2], nil
}

// login performs the password step. A successful login answers 302 towards /mfa
// (or directly to the console when MFA is disabled).
func (s *qzhuaSession) login(creds AutoLoginCredentials) (needsMFA bool, err error) {
	csrf, err := s.csrf()
	if err != nil {
		return false, err
	}
	form := url.Values{
		"_csrf":             {csrf},
		"username":          {creds.Username},
		"password":          {creds.Password},
		"continue":          {qzhuaContinueTarget},
		"deviceFingerprint": {qzhuaDeviceFingerprint},
	}
	resp, err := s.do(http.MethodPost, qzhuaLoginEndpoint, form, nil, csrf)
	if err != nil {
		return false, fmt.Errorf("qzhua login: %w", err)
	}
	switch {
	case resp.status == http.StatusFound && strings.Contains(resp.location, "/mfa"):
		return true, nil
	case resp.status == http.StatusFound && strings.Contains(resp.location, qzhuaContinueTarget):
		return false, nil
	case resp.status == http.StatusOK && strings.Contains(resp.location, "/mfa"):
		return true, nil
	default:
		return false, fmt.Errorf("qzhua login rejected (status %d, location %q)", resp.status, resp.location)
	}
}

// verifyMFA submits a TOTP code. ChmlFrp accounts here always have TOTP enabled;
// the email-code path is deliberately unsupported so a locked-out mailbox can
// never silently degrade into a half-working auto-login.
func (s *qzhuaSession) verifyMFA(secret string) error {
	code := totpCode(secret, time.Now())
	if code == "" {
		return fmt.Errorf("qzhua mfa: empty totp secret")
	}
	csrf, err := s.csrf()
	if err != nil {
		return err
	}
	resp, err := s.do(http.MethodPost, qzhuaMFAEndpoint, nil, map[string]string{
		"method": "totp",
		"code":   code,
	}, csrf)
	if err != nil {
		return fmt.Errorf("qzhua mfa: %w", err)
	}
	if resp.status != http.StatusOK || !strings.Contains(resp.body, `"success":true`) {
		return fmt.Errorf("qzhua mfa rejected (status %d): %s", resp.status, truncate(resp.body, 160))
	}
	return nil
}

// approveDevice consents to a device code on behalf of the logged-in account.
func (s *qzhuaSession) approveDevice(userCode string) error {
	verifyURL := qzhuaDeviceVerify + "?user_code=" + url.QueryEscape(userCode)
	resp, err := s.do(http.MethodGet, verifyURL, nil, nil, "")
	if err != nil {
		return fmt.Errorf("qzhua device verify page: %w", err)
	}
	if resp.status != http.StatusOK {
		return fmt.Errorf("qzhua device verify page: status %d (session lost?)", resp.status)
	}
	clientID := DefaultClientID
	if m := qzhuaClientID.FindStringSubmatch(resp.body); len(m) == 2 {
		clientID = m[1]
	}
	scope := QZhuaScope
	if m := qzhuaScopeRe.FindStringSubmatch(resp.body); len(m) == 2 {
		scope = m[1]
	}
	csrf, err := s.csrf()
	if err != nil {
		return err
	}
	form := url.Values{
		"user_code":      {userCode},
		"client_id":      {clientID},
		"scope":          {scope},
		"consent_action": {"approve"},
	}
	consent, err := s.do(http.MethodPost, qzhuaDeviceConsent, form, nil, csrf)
	if err != nil {
		return fmt.Errorf("qzhua device consent: %w", err)
	}
	if consent.status != http.StatusFound && consent.status != http.StatusOK {
		return fmt.Errorf("qzhua device consent rejected (status %d)", consent.status)
	}
	if consent.status == http.StatusFound && strings.Contains(strings.ToLower(consent.location), "error") {
		return fmt.Errorf("qzhua device consent failed: %s", consent.location)
	}
	return nil
}

// AutoAuthorize runs the whole RFC 8628 device flow headlessly and returns a
// fresh token set. It replaces the manual "click this link" step: password ->
// TOTP -> device consent -> token exchange.
func (m *OAuth2Manager) AutoAuthorize(creds AutoLoginCredentials, clientID, clientSecret string) (*domain.ChmlFrpOAuthTokenResp, error) {
	if !creds.complete() {
		return nil, fmt.Errorf("auto-login: account credentials are not configured")
	}
	dev, err := m.StartDeviceAuthorization(clientID, clientSecret)
	if err != nil {
		return nil, fmt.Errorf("auto-login: start device authorization: %w", err)
	}

	session, err := newQzhuaSession()
	if err != nil {
		return nil, err
	}
	needsMFA, err := session.login(creds)
	if err != nil {
		return nil, err
	}
	if needsMFA {
		if strings.TrimSpace(creds.TOTPSecret) == "" {
			return nil, fmt.Errorf("auto-login: account requires MFA but no TOTP secret is configured")
		}
		if err := session.verifyMFA(creds.TOTPSecret); err != nil {
			return nil, err
		}
	}
	if err := session.approveDevice(dev.UserCode); err != nil {
		return nil, err
	}

	// The token endpoint needs a moment to observe the approval.
	var lastErr error
	for attempt := 0; attempt < 12; attempt++ {
		resp, err := m.PollToken(clientID, clientSecret, dev.DeviceCode)
		if err == nil && resp != nil && resp.AccessToken != "" {
			return resp, nil
		}
		if err != nil {
			lastErr = err
		} else if resp != nil && resp.Error != "" && resp.Error != "authorization_pending" {
			lastErr = fmt.Errorf("token endpoint: %s", resp.Error)
			break
		}
		time.Sleep(2 * time.Second)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("timed out waiting for device authorization")
	}
	return nil, fmt.Errorf("auto-login: %w", lastErr)
}

// totpCode implements RFC 6238 (6 digits, 30s, SHA-1, base32 secret).
func totpCode(secret string, now time.Time) string {
	normalized := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	if normalized == "" {
		return ""
	}
	if pad := len(normalized) % 8; pad != 0 {
		normalized += strings.Repeat("=", 8-pad)
	}
	key, err := base32.StdEncoding.DecodeString(normalized)
	if err != nil {
		return ""
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(now.Unix()/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", value%1000000)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// EncodeAccountPassword packs the account secret for encrypted storage.
func EncodeAccountPassword(password, totpSecret string) ([]byte, error) {
	return json.Marshal(AutoLoginCredentials{Password: password, TOTPSecret: totpSecret})
}

// DecodeAccountSecret unpacks a stored account secret (password + TOTP).
func DecodeAccountSecret(raw []byte) (password, totpSecret string) {
	var payload AutoLoginCredentials
	if err := json.Unmarshal(raw, &payload); err == nil {
		return payload.Password, payload.TOTPSecret
	}
	return strings.TrimSpace(string(raw)), ""
}

var _ = base64.StdEncoding
