package worker

import (
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"time"

	"ashan-frp/internal/domain"
	"ashan-frp/internal/integration/chmlfrp"
	"ashan-frp/internal/repository"
	"ashan-frp/internal/service"
	"ashan-frp/internal/security"
)

type NodeSyncWorker struct {
	repo         *repository.Repository
	key          []byte
	syncInterval time.Duration
	stopCh       chan struct{}
}

func NewNodeSyncWorker(repo *repository.Repository, key []byte) *NodeSyncWorker {
	return &NodeSyncWorker{
		repo:         repo,
		key:          key,
		syncInterval: 24 * time.Hour,
		stopCh:       make(chan struct{}),
	}
}

func (w *NodeSyncWorker) Start() {
	slog.Info("node_sync_worker.started")
	go w.loop()
}

func (w *NodeSyncWorker) Stop() {
	close(w.stopCh)
}

func (w *NodeSyncWorker) loop() {
	// Sync immediately on startup
	w.SyncChmlFrpNodes()
	w.MonitorInUseNodes()

	syncTicker := time.NewTicker(w.syncInterval)
	defer syncTicker.Stop()

	inUseTicker := time.NewTicker(5 * time.Minute)
	defer inUseTicker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-syncTicker.C:
			w.SyncChmlFrpNodes()
		case <-inUseTicker.C:
			w.MonitorInUseNodes()
		}
	}
}

func (w *NodeSyncWorker) MonitorInUseNodes() {
	inUseMap, err := w.repo.GetInUseNodeMap()
	if err != nil || len(inUseMap) == 0 {
		return
	}

	for nodeID, count := range inUseMap {
		node, nErr := w.repo.FindNodeByID(nodeID)
		if nErr != nil || node == nil {
			continue
		}

		targetIP := node.RealIP
		if targetIP == "" {
			targetIP = node.EndpointURL
		}
		if targetIP == "" {
			continue
		}

		res := chmlfrp.MeasureNodeSpeed(targetIP, 80)
		if res.Reachable {
			_ = w.repo.UpdateNodeSpeedTest(node.ID, node.IsPreferredNode, res.LatencyMS, res.SpeedMbps, res.RealIP)
			node.HealthStatus = domain.HealthOnline
			_ = w.repo.UpdateNode(node)
		} else {
			slog.Warn("node_sync_worker.in_use_node_offline_warning",
				"node_id", node.ID,
				"bound_tunnels", count,
				"error", res.Error,
			)
			node.HealthStatus = domain.HealthOffline
			_ = w.repo.UpdateNode(node)

			_ = w.repo.CreateAuditLog(&domain.AuditLog{
				ID:           domain.NewID("aud"),
				AccountID:    "system",
				AccountName:  "NodeSyncWorker",
				Action:       "node.in_use_warning_offline",
				ResourceType: "node",
				ResourceID:   node.ID,
				Outcome:      "failure",
				DetailJSON:   "【使用中节点失效警告】节点 " + node.ID + " 当前关联穿透隧道，但 TCP 测速超时离线，请关注！",
			})
		}
	}
}

func (w *NodeSyncWorker) SyncChmlFrpNodes() {
	token := ""
	cred, cErr := w.repo.FindCredentialByProvider("chmlfrp")
	if cErr == nil && cred != nil && cred.EncryptedSecret != "" {
		if dec, decErr := security.Decrypt(cred.EncryptedSecret, w.key); decErr == nil {
			oauthMgr := chmlfrp.NewOAuth2Manager()
			activeToken, updatedPayload, refreshed, refErr := oauthMgr.EnsureValidToken(dec)
			if refreshed && len(updatedPayload) > 0 {
				if enc, encErr := security.Encrypt(updatedPayload, w.key); encErr == nil {
					cred.EncryptedSecret = enc
					now := time.Now()
					cred.UpdatedAt = now
					cred.LastVerifiedAt = &now
					_ = w.repo.UpsertCredential(cred)
					slog.Info("node_sync_worker.oauth_token_auto_refreshed")
				}
			}
			if activeToken != "" {
				token = activeToken
			} else if refErr == nil {
				token = string(dec)
			}
		}
	}
	if token == "" {
		return
	}

	client := chmlfrp.NewClient("token", token)
	nodes, err := client.GetNodes()
	if err != nil && cred != nil && cred.EncryptedSecret != "" {
		// If failed with 401/auth, try forced refresh once
		if dec, decErr := security.Decrypt(cred.EncryptedSecret, w.key); decErr == nil {
			_, data, isOAuth := chmlfrp.ParseToken(dec)
			if isOAuth && data != nil && data.RefreshToken != "" {
				oauthMgr := chmlfrp.NewOAuth2Manager()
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
						if enc, encErr := security.Encrypt(updatedPayload, w.key); encErr == nil {
							cred.EncryptedSecret = enc
							now := time.Now()
							cred.UpdatedAt = now
							cred.LastVerifiedAt = &now
							_ = w.repo.UpsertCredential(cred)
							client = chmlfrp.NewClient("token", newResp.AccessToken)
							nodes, err = client.GetNodes()
						}
					}
				}
			}
		}
	}
	if err != nil {
		// Refresh was not enough (revoked or already-rotated refresh token).
		// Re-authorize with the stored account password + TOTP and retry once.
		if tokenData, aErr := service.AutoLoginChmlFrp(w.repo, w.key); aErr == nil {
			slog.Info("node_sync_worker.auto_login_recovered")
			client = chmlfrp.NewClient("token", tokenData.AccessToken)
			nodes, err = client.GetNodes()
		} else {
			slog.Error("node_sync_worker.auto_login_failed", "error", aErr)
		}
	}
	if err != nil || len(nodes) == 0 {
		slog.Warn("node_sync_worker.sync_failed", "err", err)
		return
	}

	now := time.Now()
	for _, raw := range nodes {
		nodeID := strings.TrimSpace(raw.Name)
		if nodeID == "" {
			continue
		}

		notesStr := strings.TrimSpace(strings.ToLower(raw.Notes))
		areaStr := strings.TrimSpace(strings.ToLower(raw.Area))
		nameStr := strings.TrimSpace(strings.ToLower(raw.Name))
		groupStr := strings.TrimSpace(strings.ToLower(raw.NodeGroup))

		// ChmlFrp's own /node payload is authoritative: web == "yes" means
		// http/https tunnels may be hosted here. The old port and note
		// heuristics marked nodes like 成都多线-3 as web-capable and every
		// https tunnel was rejected with "该节点禁止建站".
		webSupported := strings.EqualFold(strings.TrimSpace(raw.Web), "yes")
		if strings.TrimSpace(raw.Web) == "" {
			webSupported = raw.HTTPPort > 0 || raw.HTTPSPort > 0 ||
				strings.Contains(notesStr, "web") || strings.Contains(notesStr, "建站") || strings.Contains(notesStr, "http") ||
				strings.Contains(areaStr, "建站") || strings.Contains(nameStr, "web") || strings.Contains(nameStr, "建站") ||
				groupStr == "web"
		}

		notes := strings.TrimSpace(raw.Notes)
		fangyu := strings.TrimSpace(raw.Fangyu)

		nodeIP := strings.TrimSpace(raw.IP)
		if nodeIP == "" {
			nodeIP = strings.TrimSpace(raw.RealIP)
		}
		if nodeIP == "" {
			dnsTarget := raw.Name + ".ip.chmlfrp.cn"
			if addrs, err := net.LookupHost(dnsTarget); err == nil && len(addrs) > 0 {
				for _, addr := range addrs {
					if net.ParseIP(addr) != nil && net.ParseIP(addr).To4() != nil {
						nodeIP = addr
						break
					}
				}
			}
		}
		if nodeIP == "" {
			if info, iErr := client.GetNodeInfo(nodeID); iErr == nil && info != nil {
				if info.Data.RealIP != "" {
					nodeIP = info.Data.RealIP
				} else if info.Data.IP != "" {
					nodeIP = info.Data.IP
				}
			}
		}

		if nodeIP != "" && net.ParseIP(nodeIP) == nil {
			if addrs, err := net.LookupHost(nodeIP); err == nil && len(addrs) > 0 {
				for _, addr := range addrs {
					if net.ParseIP(addr) != nil && net.ParseIP(addr).To4() != nil {
						nodeIP = addr
						break
					}
				}
			}
		}

		existing, _ := w.repo.FindNodeByID(nodeID)
		if existing == nil {
			// Older rows are keyed by name (e.g. "北京多线") rather than by the
			// synthetic "node_chmlfrp_*" ID; without this fallback every sync
			// inserted a duplicate that shadowed the real node.
			existing, _ = w.repo.FindNodeByDisplayName(raw.Name)
		}
		if existing != nil {
			existing.DisplayName = raw.Name
			existing.Notes = notes
			existing.Fangyu = fangyu
			existing.WebSupported = webSupported
			if nodeIP != "" {
				existing.RealIP = nodeIP
				existing.EndpointURL = nodeIP
			}
			if raw.Area != "" {
				existing.Region = raw.Area
			}
			existing.UpdatedAt = now
			_ = w.repo.UpdateNode(existing)
		} else {
			newNode := &domain.Node{
				ID:              nodeID,
				DisplayName:     raw.Name,
				Provider:        "chmlfrp",
				NodeType:        "frp_node",
				EndpointURL:     nodeIP,
				Region:          raw.Area,
				Status:          domain.NodeStatusActive,
				HealthStatus:    domain.HealthUnknown,
				CanonicalName:   raw.Name,
				WebSupported:    webSupported,
				Notes:           notes,
				Fangyu:          fangyu,
				RealIP:          nodeIP,
				IsPreferredNode: false,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			_ = w.repo.CreateNode(newNode)
		}
	}
	slog.Info("node_sync_worker.synced", "count", len(nodes))

	// Remove shadow rows left behind by the old ID-based upsert. They shadow the
	// real node during name resolution and silently force a hardcoded server IP.
	if err := w.repo.PruneDuplicateNodes(); err != nil {
		slog.Warn("node_sync_worker.prune_duplicates_failed", "error", err)
	}

	w.EnsureEmergencyBestNodeSelection()
}

// EnsureEmergencyBestNodeSelection runs only when the preferred pool is truly
// empty (no addressable preferred node at all). Re-electing every sync cycle
// because the tracked node's health is merely "unknown" flipped the preferred
// flag between random nodes (including 600ms overseas ones) every few minutes.
func (w *NodeSyncWorker) EnsureEmergencyBestNodeSelection() {
	if preferred, err := w.repo.ListPreferredNodes(); err == nil {
		for _, n := range preferred {
			if n.RealIP != "" || n.EndpointURL != "" {
				return // Pool already has an addressable node; failover owns the rest.
			}
		}
	}

	// Preferred pool has 0 online nodes! Scan candidate nodes with web_supported = true.
	candidates, cErr := w.repo.ListCandidateNodes()
	if cErr != nil || len(candidates) == 0 {
		return
	}

	var bestNode *domain.Node
	bestLatency := 99999

	for i := range candidates {
		c := &candidates[i]
		if c.WebSupported {
			target := c.RealIP
			if target == "" {
				target = c.EndpointURL
			}
			if target != "" {
				res := chmlfrp.MeasureNodeSpeed(target, 80)
				if res.Reachable {
					_ = w.repo.UpdateNodeSpeedTest(c.ID, false, res.LatencyMS, res.SpeedMbps, res.RealIP)
					if res.LatencyMS < bestLatency {
						bestLatency = res.LatencyMS
						bestNode = c
					}
				}
			}
		}
	}

	if bestNode != nil {
		slog.Warn("node_sync_worker.emergency_best_node_selected",
			"node_id", bestNode.ID,
			"latency_ms", bestNode.LatencyMS,
			"speed_mbps", bestNode.SpeedMbps,
		)
		bestNode.IsPreferredNode = true
		_ = w.repo.UpdateNode(bestNode)

		_ = w.repo.CreateAuditLog(&domain.AuditLog{
			ID:           domain.NewID("aud"),
			AccountID:    "system",
			AccountName:  "NodeSyncWorker",
			Action:       "node.emergency_auto_select",
			ResourceType: "node",
			ResourceID:   bestNode.ID,
			Outcome:      "success",
			DetailJSON:   "Automatically selected best candidate node " + bestNode.ID + " due to empty preferred pool",
		})
	}
}
