package chmlfrp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ashan-frp/internal/domain"
)

const (
	V2BaseURL = "https://cf-v2.uapis.cn"
)

// SanitizeTunnelName delegates to the domain helper so the control plane and
// the API client can never disagree about what upstream will accept.
func SanitizeTunnelName(raw string) string { return domain.SanitizeTunnelName(raw) }

type Client struct {
	token string
	http  *http.Client
}

// NewClient builds a client from a decrypted credential blob. The blob is either
// an OAuthTokenData JSON document or a raw access token; ChmlFrp has no password
// login left to fall back on, so an unparseable blob is a hard error at call time.
func NewClient(secret string) *Client {
	c := &Client{http: &http.Client{Timeout: 30 * time.Second}}
	tok, _, _ := ParseToken([]byte(secret))
	c.token = strings.TrimSpace(tok)
	return c
}

func (c *Client) ensureLogin() error {
	if c.token == "" {
		return fmt.Errorf("chmlfrp access token is empty; run the OAuth device authorization flow")
	}
	return nil
}

func (c *Client) GetNodes() ([]domain.ChmlFrpNode, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	req, _ := http.NewRequest("GET", V2BaseURL+"/node", nil)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chmlfrp get nodes: %w", err)
	}
	body, err := readBody(resp, "chmlfrp get nodes v2")
	if err != nil {
		return nil, err
	}
	var result struct {
		Code int                 `json:"code"`
		Data []domain.ChmlFrpNode `json:"data"`
	}
	if json.Unmarshal(body, &result) == nil && len(result.Data) > 0 {
		return result.Data, nil
	}
	var nodes []domain.ChmlFrpNode
	if json.Unmarshal(body, &nodes) == nil && len(nodes) > 0 {
		return nodes, nil
	}
	return nil, fmt.Errorf("chmlfrp get nodes: no nodes in response: %s", strings.TrimSpace(string(body)))
}

func (c *Client) GetTunnels() ([]domain.ChmlFrpTunnel, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	req, _ := http.NewRequest("GET", V2BaseURL+"/tunnel", nil)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chmlfrp get tunnels v2: %w", err)
	}
	body, err := readBody(resp, "chmlfrp get tunnels v2")
	if err != nil {
		return nil, err
	}

	var result struct {
		Code int                    `json:"code"`
		Msg  string                 `json:"msg"`
		Data []domain.ChmlFrpTunnel `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err == nil {
		if result.Code == 200 {
			if result.Data == nil {
				return []domain.ChmlFrpTunnel{}, nil
			}
			return result.Data, nil
		}
		return nil, fmt.Errorf("chmlfrp get tunnels failed (code %d): %s", result.Code, result.Msg)
	}

	var tunnels []domain.ChmlFrpTunnel
	if err := json.Unmarshal(body, &tunnels); err == nil {
		return tunnels, nil
	}

	return nil, fmt.Errorf("chmlfrp get tunnels parse: %s", string(body))
}

func (c *Client) GetNodeInfo(node string) (*domain.ChmlFrpNodeInfoResp, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/nodeinfo?token=%s&node=%s", V2BaseURL, url.QueryEscape(c.token), url.QueryEscape(node))
	resp, err := c.http.Get(u)
	if err != nil {
		return nil, fmt.Errorf("chmlfrp nodeinfo request: %w", err)
	}
	body, err := readBody(resp, "chmlfrp nodeinfo")
	if err != nil {
		return nil, err
	}
	var result domain.ChmlFrpNodeInfoResp
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("chmlfrp nodeinfo parse: %w", err)
	}
	return &result, nil
}

func (c *Client) CreateTunnel(params domain.ChmlFrpCreateTunnelReq) (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	// Upstream only accepts [A-Za-z0-9_] in tunnel names; the old "[ashan-frp]"
	// prefix made every create fail with 400 and was then masked by a dead V1 call.
	name := SanitizeTunnelName(params.TunnelName)

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		currentName := name
		if attempt > 0 {
			currentName = name + "_" + randSuffix(4)
		}

		// Ground Truth Spec: POST https://cf-v2.uapis.cn/create_tunnel with JSON body (NO Authorization header)
		v2Body := domain.ChmlFrpV2CreateTunnelBody{
			Token:       c.token,
			TunnelName:  currentName,
			Node:        params.Node,
			LocalIP:     params.LocalIP,
			PortType:    params.PortType,
			LocalPort:   params.LocalPort,
			RemotePort:  params.RemotePort,
			BandDomain:  params.BandDomain,
			Encryption:  params.Encryption,
			Compression: params.Compression,
			ExtraParams: params.ExtraParams,
		}
		jsonBytes, err := json.Marshal(v2Body)
		if err != nil {
			lastErr = fmt.Errorf("chmlfrp create tunnel v2 marshal: %w", err)
			continue
		}

		req, err := http.NewRequest("POST", V2BaseURL+"/create_tunnel", bytes.NewReader(jsonBytes))
		if err != nil {
			lastErr = fmt.Errorf("chmlfrp create tunnel v2 request: %w", err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("chmlfrp create tunnel v2: %w", err)
			continue
		}
		body, err := readBody(resp, "chmlfrp create tunnel v2")
		if err != nil {
			lastErr = err
			continue
		}
		// A 404/500 or an HTML proxy page must never be read as "created":
		// without a status + schema check the old code fell through to GetTunnels,
		// failed to find the name, and returned success anyway.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("chmlfrp create tunnel v2 http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			continue
		}
		var createResp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(body, &createResp); err != nil {
			lastErr = fmt.Errorf("chmlfrp create tunnel v2 unparseable response: %s", strings.TrimSpace(string(body)))
			continue
		}
		if createResp.Code != 200 || bodySignalsFailure(body) {
			// Surface the upstream reason verbatim: 400 "隧道名不符合规范" and
			// 401 "无效的登录状态" must never be rewritten into a generic message.
			lastErr = fmt.Errorf("chmlfrp create tunnel v2 rejected: %s", strings.TrimSpace(string(body)))
			continue
		}

		tunnels, err := c.GetTunnels()
		if err != nil {
			lastErr = fmt.Errorf("chmlfrp lookup tunnels v2: %w", err)
			continue
		}
		for _, tunnel := range tunnels {
			if tunnel.Name == currentName {
				return tunnel.ID, nil
			}
		}
		return currentName, nil
	}
	if lastErr != nil {
		return "", fmt.Errorf("chmlfrp create failed after 3 retries: %w", lastErr)
	}
	return "", fmt.Errorf("chmlfrp create failed after 3 retries")
}

func (c *Client) GetUserInfo() (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	url := V2BaseURL + "/userinfo"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("chmlfrp get userinfo: %w", err)
	}
	body, err := readBody(resp, "chmlfrp get userinfo")
	if err != nil {
		return "", err
	}

	var res struct {
		Code int `json:"code"`
		Data struct {
			UserToken string `json:"usertoken"`
			Username  string `json:"username"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("chmlfrp parse userinfo: %w", err)
	}
	return res.Data.UserToken, nil
}

func (c *Client) DeleteTunnel(tunnelID string) error {
	if err := c.ensureLogin(); err != nil {
		return err
	}

	// Ground Truth Spec: MUST BE GET https://cf-v2.uapis.cn/delete_tunnel?tunnelid={id} with Bearer Auth Header
	v2URL := fmt.Sprintf("%s/delete_tunnel?tunnelid=%s", V2BaseURL, url.QueryEscape(tunnelID))
	req, err := http.NewRequest("GET", v2URL, nil)
	if err != nil {
		return fmt.Errorf("chmlfrp delete tunnel request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("chmlfrp delete tunnel: %w", err)
	}
	body, err := readBody(resp, "chmlfrp delete tunnel v2")
	if err != nil {
		return err
	}
	// A non-2xx or non-JSON body (nginx HTML, empty 500) is not a deletion.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("chmlfrp delete tunnel http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var delResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(body, &delResp); err != nil {
		return fmt.Errorf("chmlfrp delete tunnel unparseable response: %s", strings.TrimSpace(string(body)))
	}
	if delResp.Code == 200 {
		return nil
	}
	// Only an explicit "not found" is idempotent success. "不属于" means the tunnel
	// exists but belongs to someone else — deleting locally would orphan it upstream.
	bodyStr := strings.TrimSpace(string(body))
	if strings.Contains(bodyStr, "不存在") {
		return nil
	}
	return fmt.Errorf("chmlfrp delete tunnel failed: %s", bodyStr)
}

// UpdateTunnel updates an existing tunnel's node and configuration on ChmlFrp V2 API.
func (c *Client) UpdateTunnel(tunnelID string, tunnelName string, node string, localIP string, portType string, localPort int, bandDomain string, remotePort int) error {
	if err := c.ensureLogin(); err != nil {
		return err
	}

	payload := map[string]any{
		"tunnelid":    tunnelID,
		"tunnelname":  tunnelName,
		"node":        node,
		"porttype":    portType,
		"localip":     localIP,
		"localport":   localPort,
		"banddomain":  bandDomain,
		"encryption":  "false",
		"compression": "false",
		"forceHttps":  false,
	}
	// ChmlFrp rejects any remoteport field for http/https tunnels
	// ("在 http/https 类型下不能提供远程端口(remoteport)参数"), so the field must be
	// omitted entirely rather than sent as 0.
	if portType != "http" && portType != "https" {
		payload["remoteport"] = remotePort
	}

	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", V2BaseURL+"/update_tunnel", bytes.NewReader(jsonBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("chmlfrp update tunnel: %w", err)
	}
	body, err := readBody(resp, "chmlfrp update tunnel")
	if err != nil {
		return err
	}
	if bodySignalsFailure(body) {
		return fmt.Errorf("chmlfrp update tunnel failed: %s", string(body))
	}
	return nil
}

func (c *Client) GetConfig(node string) (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}

	// Ground Truth Spec: GET https://cf-v2.uapis.cn/tunnel_config?token={access_token}&node={node_name}
	v2URL := fmt.Sprintf("%s/tunnel_config?token=%s&node=%s", V2BaseURL, url.QueryEscape(c.token), url.QueryEscape(node))
	req, err := http.NewRequest("GET", v2URL, nil)
	if err != nil {
		return "", fmt.Errorf("chmlfrp get config request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("chmlfrp get config: %w", err)
	}
	body, err := readBody(resp, "chmlfrp get config v2")
	if err != nil {
		return "", err
	}
	var result struct {
		Code    int    `json:"code"`
		Msg     string `json:"msg"`
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	if json.Unmarshal(body, &result) == nil {
		if result.Code == 200 || result.Success {
			return firstNonEmpty(result.Data, result.Message, result.Msg), nil
		}
		if result.Msg != "" || result.Message != "" {
			return "", fmt.Errorf("chmlfrp get config failed: %s", firstNonEmpty(result.Message, result.Msg))
		}
	}
	if strings.Contains(string(body), "[common]") || strings.Contains(string(body), "server_addr") {
		return string(body), nil
	}
	return "", fmt.Errorf("chmlfrp get config failed: %s", strings.TrimSpace(string(body)))
}
