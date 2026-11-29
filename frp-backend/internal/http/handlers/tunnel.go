package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"ashan-frp/internal/config"
	"ashan-frp/internal/domain"
	"ashan-frp/internal/integration/chmlfrp"
	"ashan-frp/internal/repository"
	"ashan-frp/internal/security"
)

type TunnelHandler struct {
	cfg  config.Config
	repo *repository.Repository
	key  []byte
}

func NewTunnelHandler(cfg config.Config, repo *repository.Repository, key ...[]byte) *TunnelHandler {
	var k []byte
	if len(key) > 0 && len(key[0]) > 0 {
		k = key[0]
	} else {
		k = security.DeriveEncryptionKey(cfg.EncryptionKey)
	}
	return &TunnelHandler{cfg: cfg, repo: repo, key: k}
}

func (h *TunnelHandler) List(c *gin.Context) {
	tunnels, _ := h.repo.ListTunnels(repository.TunnelFilter{
		Status: c.Query("status"), Protocol: c.Query("protocol"), ChmlfrpNode: c.Query("chmlfrp_node"),
	})
	if tunnels == nil {
		tunnels = []domain.Tunnel{}
	}
	c.JSON(http.StatusOK, domain.ResponseEnvelope{Data: map[string]any{"tunnels": tunnels}})
}

func (h *TunnelHandler) Get(c *gin.Context) {
	t, err := h.repo.FindTunnelByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, domain.ResponseEnvelope{Error: &domain.APIError{Code: "NOT_FOUND", Message: "Tunnel not found"}})
		return
	}
	c.JSON(http.StatusOK, domain.ResponseEnvelope{Data: t})
}

func (h *TunnelHandler) Create(c *gin.Context) {
	var input domain.TunnelInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INVALID_REQUEST", Message: err.Error()}})
		return
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = strings.TrimSpace(input.ProjectName)
	}
	if name == "" {
		name = strings.TrimSpace(input.Subdomain)
	}
	if name == "" && strings.TrimSpace(input.DNSDomainCNAME) != "" {
		name = strings.TrimSpace(input.DNSDomainCNAME)
	}
	tunnelType := strings.TrimSpace(input.TunnelType)
	if tunnelType == "" {
		tunnelType = strings.TrimSpace(input.Protocol)
	}
	if tunnelType == "" {
		tunnelType = "tcp"
	}
	desiredState := strings.TrimSpace(input.DesiredState)
	if desiredState == "" {
		desiredState = "enabled"
	}
	subdomain := strings.TrimSpace(input.Subdomain)
	if subdomain == "" {
		subdomain = strings.TrimSpace(input.ProjectName)
	}
	fullDomain := subdomain + "." + h.cfg.BaseDomain
	if subdomain == "" {
		fullDomain = strings.TrimSpace(input.DNSDomainCNAME)
		if fullDomain == "" {
			fullDomain = strings.TrimSpace(input.ProjectName)
		}
		if fullDomain == "" {
			fullDomain = name
		}
	}
	existing, _ := h.repo.FindTunnelByDomain(fullDomain)
	if existing != nil {
		c.JSON(http.StatusConflict, domain.ResponseEnvelope{Error: &domain.APIError{Code: "DUPLICATE_DOMAIN", Message: "Domain " + fullDomain + " already exists"}})
		return
	}
	localIP := input.LocalIP
	if localIP == "" {
		localIP = "127.0.0.1"
	}

	protocol := strings.TrimSpace(input.Protocol)
	if protocol == "" {
		protocol = tunnelType
	}
	tunnel := &domain.Tunnel{
		ID:                domain.NewID("tun"),
		NodeID:            input.NodeID,
		Name:              name,
		TunnelType:        tunnelType,
		ProjectName:       input.ProjectName,
		Subdomain:         subdomain,
		FullDomain:        fullDomain,
		Protocol:          protocol,
		LocalIP:           localIP,
		LocalPort:         input.LocalPort,
		RemotePort:        input.RemotePort,
		DNSDomainCNAME:    input.DNSDomainCNAME,
		DNSProxied:        input.DNSProxied,
		DesiredState:      desiredState,
		ChmlfrpNode:       input.ChmlfrpNode,
		ChmlfrpTunnelName: "[ashan-frp]" + name,
		CFProxied:         input.CFProxied,
		ActualState:       "pending",
		StateReason:       "Provisional - awaiting full provisioning",
		CreatedBy:         c.GetString("account_id"),
	}
	if err := h.repo.CreateTunnel(tunnel); err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INTERNAL", Message: "Failed to create tunnel"}})
		return
	}

	h.audit("tunnel.create", "tunnel", tunnel.ID, c)
	c.JSON(http.StatusCreated, domain.ResponseEnvelope{
		Data: tunnel,
		Meta: domain.ResponseMeta{Job: &domain.JobSummary{ID: domain.NewID("job"), Status: "queued", Channel: "subject:tunnel:" + tunnel.ID}},
	})

}

func (h *TunnelHandler) Update(c *gin.Context) {
	t, err := h.repo.FindTunnelByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, domain.ResponseEnvelope{Error: &domain.APIError{Code: "NOT_FOUND", Message: "Tunnel not found"}})
		return
	}
	var input domain.TunnelInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INVALID_REQUEST", Message: err.Error()}})
		return
	}
	if input.ProjectName != "" {
		t.ProjectName = input.ProjectName
	}
	if input.Subdomain != "" {
		t.Subdomain = input.Subdomain
		t.FullDomain = input.Subdomain + "." + h.cfg.BaseDomain
	}
	if input.DNSDomainCNAME != "" {
		t.DNSDomainCNAME = input.DNSDomainCNAME
	}
	if input.DNSProxied {
		t.DNSProxied = true
	}
	if input.Protocol != "" {
		t.Protocol = input.Protocol
		if t.TunnelType == "" {
			t.TunnelType = input.Protocol
		}
	}
	if input.LocalIP != "" {
		t.LocalIP = input.LocalIP
	}
	if input.LocalPort > 0 {
		t.LocalPort = input.LocalPort
	}
	if input.RemotePort > 0 {
		t.RemotePort = input.RemotePort
	}
	if input.ChmlfrpNode != "" {
		t.ChmlfrpNode = input.ChmlfrpNode
	}
	if input.CFProxied {
		t.CFProxied = true
	}
	t.ManualOverride = true
	_ = h.repo.UpdateTunnel(t)
	h.audit("tunnel.update", "tunnel", t.ID, c)
	c.JSON(http.StatusOK, domain.ResponseEnvelope{Data: t})
}

func (h *TunnelHandler) Delete(c *gin.Context) {
	t, err := h.repo.FindTunnelByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, domain.ResponseEnvelope{Error: &domain.APIError{Code: "NOT_FOUND", Message: "Tunnel not found"}})
		return
	}
	t.DesiredState = "archived"
	t.ActualState = "deprovisioning"
	_ = h.repo.UpdateTunnel(t)

	payload, _ := json.Marshal(map[string]any{"tunnel_id": t.ID, "full_domain": t.FullDomain})
	job := &domain.Job{
		ID: domain.NewID("job"), Kind: "deprovision_tunnel", TargetType: "tunnel", TargetID: t.ID,
		Status: "queued", Title: "Deprovision: " + t.ProjectName, PayloadJSON: string(payload),
		AttemptCount: 1, MaxAttempts: 3, Retryable: true, CreatedBy: c.GetString("account_id"),
	}
	_ = h.repo.CreateJob(job)

	h.audit("tunnel.archive", "tunnel", t.ID, c)
	c.JSON(http.StatusOK, domain.ResponseEnvelope{
		Data: map[string]string{"message": "Tunnel archived"},
		Meta: domain.ResponseMeta{Job: &domain.JobSummary{ID: job.ID, Status: job.Status, Channel: "subject:tunnel:" + t.ID, Kind: job.Kind, TargetType: job.TargetType, TargetID: job.TargetID}},
	})
}

func (h *TunnelHandler) ListFailoverPool(c *gin.Context) {
	tunnels, err := h.repo.ListFailoverTunnels()
	if err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{Error: &domain.APIError{Code: "DB_ERROR", Message: err.Error()}})
		return
	}
	if tunnels == nil {
		tunnels = []domain.Tunnel{}
	}
	c.JSON(http.StatusOK, domain.ResponseEnvelope{Data: map[string]any{"failover_tunnels": tunnels}})
}

func (h *TunnelHandler) SetFailoverPool(c *gin.Context) {
	var input struct {
		IsPool   bool `json:"is_failover_pool"`
		Priority int  `json:"failover_priority"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INVALID_REQUEST", Message: err.Error()}})
		return
	}
	id := c.Param("id")
	t, err := h.repo.FindTunnelByID(id)
	if err != nil {
		c.JSON(http.StatusNotFound, domain.ResponseEnvelope{Error: &domain.APIError{Code: "NOT_FOUND", Message: "Tunnel not found"}})
		return
	}
	t.IsFailoverPool = input.IsPool
	t.FailoverPriority = input.Priority
	if err := h.repo.UpdateFailoverPriority(id, input.IsPool, input.Priority); err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{Error: &domain.APIError{Code: "DB_ERROR", Message: err.Error()}})
		return
	}
	h.audit("tunnel.set_failover_pool", "tunnel", id, c)
	c.JSON(http.StatusOK, domain.ResponseEnvelope{Data: t})
}

func (h *TunnelHandler) Provision(c *gin.Context) {
	t, err := h.repo.FindTunnelByID(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, domain.ResponseEnvelope{Error: &domain.APIError{Code: "NOT_FOUND", Message: "Tunnel not found"}})
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"tunnel_id": t.ID, "full_domain": t.FullDomain, "protocol": t.Protocol,
		"local_port": t.LocalPort, "chmlfrp_node": t.ChmlfrpNode, "cf_proxied": t.CFProxied,
	})
	job := &domain.Job{
		ID: domain.NewID("job"), Kind: "provision_tunnel", TargetType: "tunnel", TargetID: t.ID,
		Status: "queued", Title: "Provision: " + t.ProjectName, PayloadJSON: string(payload),
		AttemptCount: 1, MaxAttempts: 5, Retryable: true, CreatedBy: c.GetString("account_id"),
	}
	if err := h.repo.CreateJob(job); err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INTERNAL", Message: "Failed to queue tunnel provisioning"}})
		return
	}
	t.ActualState = "provisioning"
	t.StateReason = "Job " + job.ID + " queued"
	if err := h.repo.UpdateTunnel(t); err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{Error: &domain.APIError{Code: "INTERNAL", Message: "Failed to persist tunnel state"}})
		return
	}
	c.JSON(http.StatusAccepted, domain.ResponseEnvelope{
		Data: t,
		Meta: domain.ResponseMeta{Job: &domain.JobSummary{ID: job.ID, Status: job.Status, Channel: "subject:tunnel:" + t.ID, Kind: job.Kind, TargetType: job.TargetType, TargetID: job.TargetID}},
	})
}

func (h *TunnelHandler) SyncChmlFrp(c *gin.Context) {
	cred, credErr := h.repo.FindCredentialByProvider("chmlfrp")
	if credErr != nil || cred == nil || cred.EncryptedSecret == "" {
		c.JSON(http.StatusBadRequest, domain.ResponseEnvelope{
			Error: &domain.APIError{Code: "CHMLFRP_NOT_LOGGED_IN", Message: "未配置或未登录 ChmlFrp 服务商凭据，请在【设置中心】填写 Token 或账号密码"},
		})
		return
	}

	rawSecret, err := security.Decrypt(cred.EncryptedSecret, h.key)
	if err != nil {
		c.JSON(http.StatusInternalServerError, domain.ResponseEnvelope{
			Error: &domain.APIError{Code: "INTERNAL", Message: "Failed to decrypt ChmlFrp credentials"},
		})
		return
	}

	oauthMgr := chmlfrp.NewOAuth2Manager()
	activeToken, updatedPayload, refreshed, _ := oauthMgr.EnsureValidToken(rawSecret)
	if refreshed && len(updatedPayload) > 0 {
		if enc, encErr := security.Encrypt(updatedPayload, h.key); encErr == nil {
			cred.EncryptedSecret = enc
			now := time.Now()
			cred.UpdatedAt = now
			cred.LastVerifiedAt = &now
			_ = h.repo.UpsertCredential(cred)
		}
	}

	token := ""
	if activeToken != "" {
		token = activeToken
	} else {
		var creds domain.ChmlFrpCredentials
		if json.Unmarshal(rawSecret, &creds) == nil && creds.Password != "" {
			token = creds.Password
		} else {
			token = string(rawSecret)
		}
	}

	if token == "" {
		c.JSON(http.StatusUnauthorized, domain.ResponseEnvelope{
			Error: &domain.APIError{Code: "CHMLFRP_NOT_LOGGED_IN", Message: "ChmlFrp Token 为空，请在【设置中心】重新登录配置"},
		})
		return
	}

	client := chmlfrp.NewClient("token", token)
	remoteTunnels, err := client.GetTunnels()
	if err != nil && cred != nil && cred.EncryptedSecret != "" {
		// If failed with 401/auth, try forced refresh once
		if dec, decErr := security.Decrypt(cred.EncryptedSecret, h.key); decErr == nil {
			_, data, isOAuth := chmlfrp.ParseToken(dec)
			if isOAuth && data != nil && data.RefreshToken != "" {
				if newResp, rErr := oauthMgr.RefreshAccessToken("", "", data.RefreshToken); rErr == nil && newResp.AccessToken != "" {
					data.AccessToken = newResp.AccessToken
					if newResp.RefreshToken != "" {
						data.RefreshToken = newResp.RefreshToken
					}
					if newResp.ExpiresIn > 0 {
						data.ExpiresIn = newResp.ExpiresIn
						data.ExpiresAt = time.Now().Add(time.Duration(newResp.ExpiresIn) * time.Second)
					}
					if updatedPayload, mErr := json.Marshal(data); mErr == nil {
						if enc, encErr := security.Encrypt(updatedPayload, h.key); encErr == nil {
							cred.EncryptedSecret = enc
							now := time.Now()
							cred.UpdatedAt = now
							cred.LastVerifiedAt = &now
							_ = h.repo.UpsertCredential(cred)
							client = chmlfrp.NewClient("token", newResp.AccessToken)
							remoteTunnels, err = client.GetTunnels()
						}
					}
				}
			}
		}
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, domain.ResponseEnvelope{
			Error: &domain.APIError{Code: "CHMLFRP_API_ERROR", Message: err.Error()},
		})
		return
	}

	remoteNames := make(map[string]bool)
	syncedCount := 0
	for _, rt := range remoteTunnels {
		tName := rt.GetName()
		if strings.TrimSpace(tName) == "" {
			continue
		}
		cleanName := strings.TrimPrefix(tName, "[ashan-frp]")
		remoteNames[cleanName] = true
		localPort := rt.GetLocalPort()
		if localPort == 0 && rt.NPort != "" {
			localPort, _ = strconv.Atoi(rt.NPort)
		}
		remotePort := rt.GetRemotePort()
		if remotePort == 0 && rt.DPort != "" {
			remotePort, _ = strconv.Atoi(rt.DPort)
		}
		if remotePort == 0 && rt.Dorp != "" {
			remotePort, _ = strconv.Atoi(rt.Dorp)
		}
		localIP := rt.GetLocalIP()
		protocol := strings.ToLower(strings.TrimSpace(rt.GetType()))
		if protocol == "" {
			protocol = "tcp"
		}
		fullDomain := strings.TrimSpace(rt.GetDomain())

		existing, _ := h.repo.FindTunnelByName(cleanName)
		if existing != nil {
			existing.ChmlfrpNode = rt.Node
			existing.ChmlfrpTunnelName = tName
			// Persist the upstream tunnel id. Without it, a failover sends an
			// empty/invalid tunnelid to POST /update_tunnel and every migration
			// dies with "无效的 tunnelid".
			if rID := rt.GetID(); rID != "" {
				existing.ChmlfrpTunnelID = rID
			}
			existing.LocalIP = localIP
			if localPort > 0 {
				existing.LocalPort = localPort
			}
			if remotePort > 0 {
				existing.RemotePort = remotePort
			}
			if fullDomain != "" {
				existing.FullDomain = fullDomain
			}
			existing.Protocol = protocol
			_ = h.repo.UpdateTunnel(existing)
		} else {
			newTun := &domain.Tunnel{
				ID:                domain.NewID("tun"),
				ProjectName:       cleanName,
				Subdomain:         cleanName,
				FullDomain:        fullDomain,
				Protocol:          protocol,
				Name:              cleanName,
				TunnelType:        protocol,
				DesiredState:      "enabled",
				LocalIP:           localIP,
				LocalPort:         localPort,
				RemotePort:        remotePort,
				ChmlfrpNode:       rt.Node,
				ChmlfrpTunnelName: tName,
				ChmlfrpTunnelID:   rt.GetID(),
				ActualState:       "running",
				StateReason:       "Synced from ChmlFrp API",
				CreatedBy:         c.GetString("account_id"),
			}
			_ = h.repo.CreateTunnel(newTun)
		}
		syncedCount++
	}

	// Purge local obsolete tunnels that were synced from ChmlFrp but no longer exist upstream
	localTunnels, _ := h.repo.ListTunnels(repository.TunnelFilter{})
	for _, lt := range localTunnels {
		if lt.StateReason == "Synced from ChmlFrp API" && !remoteNames[lt.Name] {
			_ = h.repo.DeleteTunnel(lt.ID)
		}
	}

	h.audit("tunnel.sync_chmlfrp", "chmlfrp", "tunnels", c)
	c.JSON(http.StatusOK, domain.ResponseEnvelope{
		Data: map[string]any{
			"message":      fmt.Sprintf("Successfully synced %d tunnels from ChmlFrp API", syncedCount),
			"synced_count": syncedCount,
		},
	})
}

func (h *TunnelHandler) audit(action string, resType string, resID string, c *gin.Context) {
	accID := c.GetString("account_id")
	acc, _ := h.repo.FindAccountByID(accID)
	name := ""
	if acc != nil {
		name = acc.LoginName
	}
	_ = h.repo.CreateAuditLog(&domain.AuditLog{
		ID: domain.NewID("aud"), AccountID: accID, AccountName: name,
		Action: action, ResourceType: resType, ResourceID: resID,
		RequestID: c.GetString("request_id"), TraceID: c.GetString("trace_id"), Outcome: "success", IPAddress: c.ClientIP(), UserAgent: c.GetHeader("User-Agent"),
	})
}
