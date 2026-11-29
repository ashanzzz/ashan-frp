package worker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ashan-frp/internal/domain"
	"ashan-frp/internal/frpc"
	"ashan-frp/internal/integration/chmlfrp"
	"ashan-frp/internal/integration/cloudflare"
	"ashan-frp/internal/repository"
	"ashan-frp/internal/service"
	"ashan-frp/internal/security"
)

const SettingKeyFailover = "failover_settings"

// FailoverSupervisor monitors active FRP node health, tracks continuous offline duration,
// migrates tunnels on failure (after 10 minutes offline threshold), and conducts weekly early-morning
// speed tests to optimize toward nodes with faster download throughput and lower latency.
type FailoverSupervisor struct {
	repo         *repository.Repository
	frpcMgr      *frpc.Manager
	key          []byte
	pollInterval time.Duration
	stopCh       chan struct{}
	mu           sync.RWMutex

	// In-memory runtime tracking
	currentTrackedNode     string
	currentTrackedIP       string
	isOnline               bool
	firstOfflineAt         *time.Time
	lastCheckedAt          time.Time
	lastFailoverAt         *time.Time
	lastFailoverLog        string
	lastOptimizeAt         *time.Time
	lastOptimizeLog        string
	candidateBestNode      string
	candidateBestLatency   int
	candidateBestSpeedMbps float64

	// quarantine holds nodes that just failed a real switch attempt, so the
	// next failover does not waste a migration cycle on the same dead end.
	quarantine map[string]time.Time
}

// NewFailoverSupervisor creates a new auto-failover supervisor.
func NewFailoverSupervisor(repo *repository.Repository, frpcMgr *frpc.Manager, key []byte) *FailoverSupervisor {
	return &FailoverSupervisor{
		repo:         repo,
		frpcMgr:      frpcMgr,
		key:          key,
		pollInterval: 30 * time.Second,
		stopCh:       make(chan struct{}),
		isOnline:     true,
		quarantine:   make(map[string]time.Time),
	}
}

// isQuarantined reports whether a node recently failed a real switch attempt.
func (s *FailoverSupervisor) isQuarantined(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	until, ok := s.quarantine[name]
	return ok && time.Now().Before(until)
}

// quarantineNode parks a node for a while after it failed to serve traffic.
func (s *FailoverSupervisor) quarantineNode(name string, d time.Duration) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quarantine == nil {
		s.quarantine = make(map[string]time.Time)
	}
	s.quarantine[name] = time.Now().Add(d)
}

// clearQuarantine releases a node that just proved it can serve traffic.
func (s *FailoverSupervisor) clearQuarantine(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.quarantine, name)
}

// NewFailoverMonitor preserves backwards compatibility.
func NewFailoverMonitor(repo *repository.Repository, key []byte) *FailoverSupervisor {
	return NewFailoverSupervisor(repo, nil, key)
}

func (s *FailoverSupervisor) Start() {
	slog.Info("failover_supervisor.started")
	go s.loop()
}

func (s *FailoverSupervisor) Stop() {
	close(s.stopCh)
}

func (s *FailoverSupervisor) loop() {
	// Execute immediately on startup
	s.CheckHeartbeat()

	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.CheckHeartbeat()
			s.checkWeeklyOptimizeSchedule()
		}
	}
}

// checkWeeklyOptimizeSchedule executes early Monday morning weekly optimization (03:30 AM).
func (s *FailoverSupervisor) checkWeeklyOptimizeSchedule() {
	settings := s.GetSettings()
	if !settings.WeeklyOptimizeEnabled {
		return
	}
	now := time.Now()
	// Target: Monday 03:30 ~ 03:35 AM
	if now.Weekday() == time.Monday && now.Hour() == 3 && now.Minute() >= 30 && now.Minute() <= 35 {
		s.mu.RLock()
		lastOpt := s.lastOptimizeAt
		s.mu.RUnlock()
		if lastOpt == nil || time.Since(*lastOpt) > 20*time.Hour {
			slog.Info("failover.weekly_optimize_timer_triggered", "time", now)
			_, _ = s.OptimizeWeeklyBestNode("Weekly Monday 03:30 AM scheduled optimization", false)
		}
	}
}

// GetSettings retrieves failover settings from SQLite, defaulting to auto_failover_enabled = true, 10m threshold.
func (s *FailoverSupervisor) GetSettings() domain.FailoverSettings {
	def := domain.FailoverSettings{
		AutoFailoverEnabled:    true,
		OfflineThresholdMin:    10,
		HeartbeatIntervalSec:   30,
		WeeklyOptimizeEnabled:  true,
		WeeklyOptimizeSchedule: "Monday 03:30",
		MinImprovementPct:      15,
	}
	setting, err := s.repo.GetSetting(SettingKeyFailover)
	if err != nil || setting == nil || setting.ValueJSON == "" {
		return def
	}
	var res domain.FailoverSettings
	if err := json.Unmarshal([]byte(setting.ValueJSON), &res); err != nil {
		return def
	}
	if res.OfflineThresholdMin <= 0 {
		res.OfflineThresholdMin = 10
	}
	if res.HeartbeatIntervalSec <= 0 {
		res.HeartbeatIntervalSec = 30
	}
	if res.MinImprovementPct <= 0 {
		res.MinImprovementPct = 15
	}
	if res.WeeklyOptimizeSchedule == "" {
		res.WeeklyOptimizeSchedule = "Monday 03:30"
	}
	return res
}

// SaveSettings persists failover settings to SQLite.
func (s *FailoverSupervisor) SaveSettings(settings domain.FailoverSettings) error {
	bytes, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return s.repo.SetSetting(SettingKeyFailover, string(bytes))
}

// GetStatus returns the current failover engine status and tracked node health.
func (s *FailoverSupervisor) GetStatus() domain.FailoverStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	settings := s.GetSettings()
	continuousMin := 0
	if s.firstOfflineAt != nil {
		continuousMin = int(time.Since(*s.firstOfflineAt).Minutes())
	}

	return domain.FailoverStatus{
		AutoFailoverEnabled:    settings.AutoFailoverEnabled,
		TrackedNode:            s.currentTrackedNode,
		TrackedNodeIP:          s.currentTrackedIP,
		TrackedNodeOnline:      s.isOnline,
		FirstOfflineAt:         s.firstOfflineAt,
		ContinuousOfflineMin:   continuousMin,
		OfflineThresholdMin:    settings.OfflineThresholdMin,
		WeeklyOptimizeEnabled:  settings.WeeklyOptimizeEnabled,
		LastCheckedAt:          s.lastCheckedAt,
		LastFailoverAt:         s.lastFailoverAt,
		LastFailoverLog:        s.lastFailoverLog,
		LastOptimizeAt:         s.lastOptimizeAt,
		LastOptimizeLog:        s.lastOptimizeLog,
		CandidateBestNode:      s.candidateBestNode,
		CandidateBestLatency:   s.candidateBestLatency,
		CandidateBestSpeedMbps: s.candidateBestSpeedMbps,
	}
}

// CheckHeartbeat runs a single health check probe on the currently used FRP node.
func (s *FailoverSupervisor) CheckHeartbeat() {
	settings := s.GetSettings()
	now := time.Now()

	s.mu.Lock()
	s.lastCheckedAt = now
	s.mu.Unlock()

	// 1. Find active tunnels in repository
	tunnels, err := s.repo.ListTunnels(repository.TunnelFilter{})
	if err != nil || len(tunnels) == 0 {
		return
	}

	// Identify which ChmlFrp node is actively serving running tunnels
	var activeNodeName string
	var activeNodeIP string
	for _, t := range tunnels {
		if (t.ActualState == "running" || t.DesiredState == domain.TunnelDesiredEnabled) && t.ChmlfrpNode != "" {
			activeNodeName = t.ChmlfrpNode
			activeNodeIP = t.NodeRealIP
			break
		}
	}
	if activeNodeName == "" {
		return
	}

	// If node IP is empty, lookup node record or resolve DNS
	if activeNodeIP == "" {
		if node, _ := s.repo.FindNodeByID(activeNodeName); node != nil {
			activeNodeIP = node.RealIP
			if activeNodeIP == "" {
				activeNodeIP = node.EndpointURL
			}
		}
	}
	if activeNodeIP == "" {
		if addrs, err := net.LookupHost(activeNodeName + ".ip.chmlfrp.cn"); err == nil && len(addrs) > 0 {
			activeNodeIP = addrs[0]
		}
	}

	s.mu.Lock()
	s.currentTrackedNode = activeNodeName
	s.currentTrackedIP = activeNodeIP
	s.mu.Unlock()

	if !settings.AutoFailoverEnabled {
		s.mu.Lock()
		s.firstOfflineAt = nil
		s.mu.Unlock()
		return
	}

	// 2. Probe connectivity to the active node.
	// A node is only usable when its FRPS control port answers AND the HTTPS
	// frontend completes a TLS handshake. Port-80 reachability or an upstream
	// "online" flag is not proof — that shortcut previously hid a dead node for
	// three days while frpc looped on "connection refused".
	probeSuccess := false
	if activeNodeIP != "" {
		probeSuccess = nodeCarriesTunnels(activeNodeIP)
	}

	// 2b. Even when the node answers probes, a frpc process that keeps dying
	// right after start proves the node cannot serve us (refused login,
	// rejected proxy parameters, wrong node binding). Such failures never heal
	// by retrying, so rotate away without waiting for the full threshold.
	frpcFailing := s.frpcFailureStreak()
	if frpcFailing {
		slog.Warn("failover.frpc_unhealthy_override",
			"node", activeNodeName, "ip", activeNodeIP,
			"probe_success", probeSuccess,
			"reason", "frpc keeps exiting right after start",
		)
	}

	if probeSuccess && !frpcFailing {
		s.mu.Lock()
		if !s.isOnline && s.firstOfflineAt != nil {
			slog.Info("failover.node_recovered_online",
				"node", activeNodeName,
				"ip", activeNodeIP,
				"was_offline_since", s.firstOfflineAt,
			)
		}
		s.isOnline = true
		s.firstOfflineAt = nil
		s.mu.Unlock()
		return
	}

	// Probe Failed: Node is OFFLINE
	s.mu.Lock()
	s.isOnline = false
	if s.firstOfflineAt == nil {
		s.firstOfflineAt = &now
		slog.Warn("failover.node_offline_detected",
			"node", activeNodeName,
			"ip", activeNodeIP,
			"detected_at", now,
		)
	}
	continuousMin := int(now.Sub(*s.firstOfflineAt).Minutes())
	s.mu.Unlock()

	slog.Warn("failover.node_offline_heartbeat",
		"node", activeNodeName,
		"ip", activeNodeIP,
		"continuous_minutes", continuousMin,
		"threshold_minutes", settings.OfflineThresholdMin,
	)

	// Trigger failover if offline duration reaches or exceeds threshold (default 10 mins)
	if continuousMin >= settings.OfflineThresholdMin {
		slog.Error("failover.threshold_reached_initiating_failover",
			"node", activeNodeName,
			"ip", activeNodeIP,
			"continuous_minutes", continuousMin,
			"threshold_minutes", settings.OfflineThresholdMin,
		)
		if err := s.ExecuteFailover(activeNodeName, activeNodeIP, continuousMin); err != nil {
			slog.Error("failover.execution_failed", "error", err)
		}
	}
}

// TriggerFailoverManual manually triggers failover migration for testing or emergency.
func (s *FailoverSupervisor) TriggerFailoverManual(reason string) (*domain.FailoverStatus, error) {
	s.mu.RLock()
	node := s.currentTrackedNode
	ip := s.currentTrackedIP
	s.mu.RUnlock()

	if node == "" {
		node = "北京多线"
		ip = "82.156.215.91"
	}
	err := s.ExecuteFailover(node, ip, 0)
	st := s.GetStatus()
	return &st, err
}

// ExecuteFailover coordinates the end-to-end failover: speed tests candidate nodes,
// selects the lowest latency online node, updates ChmlFrp tunnels, updates Cloudflare DNS,
// and restarts the local FRPC process.
func (s *FailoverSupervisor) ExecuteFailover(failedNode, failedIP string, continuousMin int) error {
	now := time.Now()
	slog.Info("failover.start_execution", "failed_node", failedNode, "failed_ip", failedIP)

	// Step 1: Discover best candidate node
	candidates, err := s.repo.ListNodes(repository.NodeFilter{})
	if err != nil || len(candidates) == 0 {
		logMsg := fmt.Sprintf("Failover failed: Tracked node %s (%s) offline %d min, but 0 candidate nodes in database", failedNode, failedIP, continuousMin)
		s.recordAudit("node.auto_failover_aborted", failedNode, "failed", logMsg)
		return fmt.Errorf("%s", logMsg)
	}

	type CandidateResult struct {
		node    domain.Node
		latency int
		speed   float64
	}
	var viable []CandidateResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	// Test candidates concurrently
	for _, n := range candidates {
		// Filter: must support web, must not be the failed node, and must not
		// be parked after a recent failed switch attempt.
		if !n.WebSupported || n.DisplayName == failedNode || n.ID == failedNode || n.RealIP == failedIP {
			continue
		}
		if s.isQuarantined(n.DisplayName) {
			slog.Info("failover.skip_quarantined_candidate", "node", n.DisplayName)
			continue
		}
		targetIP := n.RealIP
		if targetIP == "" {
			targetIP = n.EndpointURL
		}
		if targetIP == "" {
			continue
		}

		wg.Add(1)
		go func(node domain.Node, ip string) {
			defer wg.Done()
			// A node that answers on 80/443 but cannot accept FRPS control
			// connections (or whose HTTPS frontend is hung) can never carry
			// our tunnels — never let it become a failover candidate.
			if !nodeCarriesTunnels(ip) {
				return
			}
			res := chmlfrp.MeasureNodeSpeed(ip, 80)
			if res.Reachable && res.LatencyMS > 0 {
				mu.Lock()
				viable = append(viable, CandidateResult{node: node, latency: res.LatencyMS, speed: res.SpeedMbps})
				mu.Unlock()
			}
		}(n, targetIP)
	}
	wg.Wait()

	if len(viable) == 0 {
		logMsg := fmt.Sprintf("Failover failed: Tracked node %s (%s) offline %d min, but 0 candidate nodes reachable", failedNode, failedIP, continuousMin)
		s.recordAudit("node.auto_failover_aborted", failedNode, "failed", logMsg)
		return fmt.Errorf("%s", logMsg)
	}

	// Rank candidates: lowest latency first, higher throughput as tie-breaker.
	sort.Slice(viable, func(i, j int) bool {
		if viable[i].latency == viable[j].latency {
			return viable[i].speed > viable[j].speed
		}
		return viable[i].latency < viable[j].latency
	})

	original := domain.Node{DisplayName: failedNode, RealIP: failedIP}
	current := original
	var failures []string

	for idx, cand := range viable {
		s.mu.Lock()
		s.candidateBestNode = cand.node.DisplayName
		s.candidateBestLatency = cand.latency
		s.candidateBestSpeedMbps = cand.speed
		s.mu.Unlock()

		slog.Info("failover.trying_candidate",
			"rank", idx+1, "of", len(viable),
			"node", cand.node.DisplayName, "ip", cand.node.RealIP,
			"latency_ms", cand.latency, "speed_mbps", cand.speed)

		// Step 2 & 3 & 4: migrate tunnels, sync DNS, reload FRPC.
		migratedTunnels, dnsUpdatedCount, mErr := s.MigrateToNode(cand.node, current.DisplayName, current.RealIP)
		if mErr != nil {
			failures = append(failures, fmt.Sprintf("%s(迁移失败: %v)", cand.node.DisplayName, mErr))
			slog.Error("failover.candidate_migration_failed", "node", cand.node.DisplayName, "error", mErr)
			s.quarantineNode(cand.node.DisplayName, 30*time.Minute)
			continue
		}

		// Only commit when the public endpoints really answer. Phase 1 proves
		// the new edge serves all five domains directly (no DNS dependency),
		// phase 2 waits for public DNS to converge on the 60s-TTL records.
		if _, _, vErr := s.waitForVerifiedDomains(cand.node.RealIP, 180*time.Second); vErr != nil {
			failures = append(failures, fmt.Sprintf("%s(公网验证失败: %v)", cand.node.DisplayName, vErr))
			slog.Warn("failover.candidate_rejected", "node", cand.node.DisplayName, "error", vErr)
			s.quarantineNode(cand.node.DisplayName, 30*time.Minute)
			// Tunnels now live on this candidate; the next iteration migrates
			// from it, so no extra rollback hop is needed.
			current = cand.node
			continue
		}

		// Say what actually triggered the move. A frpc crash loop rotates away
		// before the offline threshold is reached, so a blanket "offline N
		// minutes" line read as a 0-minute (i.e. bogus) decision in the audit.
		thresholdMin := s.GetSettings().OfflineThresholdMin
		trigger := fmt.Sprintf("判定离线 %d 分钟（阈值 %d 分钟）", continuousMin, thresholdMin)
		if continuousMin < thresholdMin {
			trigger = fmt.Sprintf("frpc 连续启动失败/手动触发（离线 %d 分钟，未达阈值 %d 分钟）", continuousMin, thresholdMin)
		}
		summaryLog := fmt.Sprintf("触发自动故障转移：节点 [%s](%s) %s，已切换至 [%s](%s, 延迟 %dms, 速度 %.1f Mbps)。完成 %d 条隧道迁移、%d 条 Cloudflare 解析同步，5 个核心域名全部验证通过。",
			failedNode, failedIP, trigger, cand.node.DisplayName, cand.node.RealIP, cand.latency, cand.speed, len(migratedTunnels), dnsUpdatedCount)

		s.recordAudit("node.auto_failover", cand.node.DisplayName, "success", summaryLog)
		s.clearQuarantine(cand.node.DisplayName)

		s.mu.Lock()
		s.firstOfflineAt = nil
		s.isOnline = true
		s.currentTrackedNode = cand.node.DisplayName
		s.currentTrackedIP = cand.node.RealIP
		s.lastFailoverAt = &now
		s.lastFailoverLog = summaryLog
		s.mu.Unlock()

		slog.Info("failover.completed_successfully", "summary", summaryLog)
		return nil
	}

	// Nothing worked: restore the original node so the recorded state stays
	// coherent, then surface the failure instead of pretending success.
	if current.DisplayName != original.DisplayName {
		if _, _, rbErr := s.MigrateToNode(original, current.DisplayName, current.RealIP); rbErr != nil {
			slog.Error("failover.restore_original_failed", "error", rbErr)
		}
	}
	logMsg := fmt.Sprintf("故障转移失败：节点 [%s](%s) 判定离线 %d 分钟，%d 个候选节点均未通过公网验证：%s",
		failedNode, failedIP, continuousMin, len(viable), strings.Join(failures, "; "))

	s.recordAudit("node.auto_failover_aborted", failedNode, "failed", logMsg)
	return fmt.Errorf("%s", logMsg)
}

// OptimizeWeeklyBestNode conducts comprehensive speed tests on candidate nodes (evaluating download speed
// and TCP latency), performs pre-switch logging/notification, hot-migrates all core tunnels to the superior node,
// executes post-switch domain verification, and performs automatic self-healing rollback if any endpoint breaks.
func (s *FailoverSupervisor) OptimizeWeeklyBestNode(reason string, force bool) (*domain.FailoverStatus, error) {
	now := time.Now()
	settings := s.GetSettings()

	s.mu.RLock()
	currentNodeName := s.currentTrackedNode
	currentNodeIP := s.currentTrackedIP
	s.mu.RUnlock()

	if currentNodeName == "" {
		currentNodeName = "北京多线"
		currentNodeIP = "82.156.215.91"
	}

	slog.Info("failover.weekly_optimize_start", "current_node", currentNodeName, "current_ip", currentNodeIP, "reason", reason)

	// Step 1: Measure current node baseline
	currSpeed := chmlfrp.MeasureNodeSpeed(currentNodeIP, 80)
	currLatency := currSpeed.LatencyMS
	if currLatency <= 0 {
		currLatency = 999
	}
	currThroughput := currSpeed.SpeedMbps

	// Step 2: Concurrently probe all candidate nodes supporting Web
	candidates, err := s.repo.ListNodes(repository.NodeFilter{})
	if err != nil || len(candidates) == 0 {
		return nil, fmt.Errorf("weekly optimize: no candidate nodes in database: %w", err)
	}

	type ScoredCandidate struct {
		node    domain.Node
		latency int
		speed   float64
		score   float64
	}
	var viable []ScoredCandidate
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, n := range candidates {
		if !n.WebSupported {
			continue
		}
		if s.isQuarantined(n.DisplayName) {
			continue
		}
		targetIP := n.RealIP
		if targetIP == "" {
			targetIP = n.EndpointURL
		}
		if targetIP == "" {
			continue
		}

		wg.Add(1)
		go func(node domain.Node, ip string) {
			defer wg.Done()
			// Never score a node that cannot accept FRPS control connections
			// or whose HTTPS frontend is hung.
			if !nodeCarriesTunnels(ip) {
				return
			}
			res := chmlfrp.MeasureNodeSpeed(ip, 80)
			if res.Reachable && res.LatencyMS > 0 {
				// Score favors higher download throughput while penalizing high latency
				// Score = (SpeedMbps * 5.0) - LatencyMS
				score := (res.SpeedMbps * 5.0) - float64(res.LatencyMS)
				mu.Lock()
				viable = append(viable, ScoredCandidate{
					node:    node,
					latency: res.LatencyMS,
					speed:   res.SpeedMbps,
					score:   score,
				})
				mu.Unlock()
			}
		}(n, targetIP)
	}
	wg.Wait()

	if len(viable) == 0 {
		return nil, fmt.Errorf("weekly optimize: no reachable candidate nodes during speed test")
	}

	// Sort candidates by highest score
	sort.Slice(viable, func(i, j int) bool {
		return viable[i].score > viable[j].score
	})
	best := viable[0]
	bestNode := best.node

	// Update cached best candidate
	s.mu.Lock()
	s.candidateBestNode = bestNode.DisplayName
	s.candidateBestLatency = best.latency
	s.candidateBestSpeedMbps = best.speed
	s.mu.Unlock()

	// Calculate improvement percentage over current node
	currScore := (currThroughput * 5.0) - float64(currLatency)
	improvementPct := 0.0
	if currScore > 0 {
		improvementPct = ((best.score - currScore) / currScore) * 100.0
	} else if best.score > currScore {
		improvementPct = 100.0
	}

	minRequiredPct := float64(settings.MinImprovementPct)
	if minRequiredPct <= 0 {
		minRequiredPct = 15.0
	}

	// If current node is already the best or candidate does not meet the improvement threshold
	if !force && (bestNode.DisplayName == currentNodeName || bestNode.RealIP == currentNodeIP || improvementPct < minRequiredPct) {
		msg := fmt.Sprintf("周度优选巡检完成：当前节点 [%s](%s) 表现优异（延迟 %dms，下载速度 %.1f Mbps）。候选最优节点 [%s](%s, 延迟 %dms, 速度 %.1f Mbps) 性能提升幅度 (%.1f%%) 未达 %d%% 切换门槛，保持当前节点稳定运行。",
			currentNodeName, currentNodeIP, currLatency, currThroughput, bestNode.DisplayName, bestNode.RealIP, best.latency, best.speed, improvementPct, int(minRequiredPct))

		s.recordAudit("node.weekly_optimize_skipped", currentNodeName, "success", msg)

		s.mu.Lock()
		s.lastOptimizeAt = &now
		s.lastOptimizeLog = msg
		s.mu.Unlock()

		st := s.GetStatus()
		return &st, nil
	}

	// Candidate is significantly faster: initiate proactive migration
	preLog := fmt.Sprintf("启动周度节点优选切换：原节点 [%s](%s, 延迟 %dms, 速度 %.1f Mbps) -> 优选节点 [%s](%s, 延迟 %dms, 速度 %.1f Mbps, 性能提升 %.1f%%)。",
		currentNodeName, currentNodeIP, currLatency, currThroughput, bestNode.DisplayName, bestNode.RealIP, best.latency, best.speed, improvementPct)
	slog.Info("failover.weekly_optimize_migrating", "detail", preLog)
	s.recordAudit("node.weekly_optimize_started", bestNode.DisplayName, "running", preLog)

	// Save previous node for self-healing rollback
	prevNode := domain.Node{
		DisplayName: currentNodeName,
		RealIP:      currentNodeIP,
	}

	migratedTunnels, dnsCount, mErr := s.MigrateToNode(bestNode, currentNodeName, currentNodeIP)
	if mErr != nil {
		s.recordAudit("node.weekly_optimize_aborted", bestNode.DisplayName, "failed", mErr.Error())
		return nil, mErr
	}

	// Wait for FRPC to connect, register its proxies and for DNS to settle.
	// A fixed 2s sleep is far too short: it made the previous switch look broken
	// and triggered a pointless rollback while the migration was still settling.
	probeResults, dnsConverged, vErr := s.waitForVerifiedDomains(bestNode.RealIP, 180*time.Second)
	if vErr != nil {
		slog.Error("failover.weekly_optimize_failed_broken_initiating_rollback", "error", vErr)
		// Automatic Self-Healing Rollback
		_, _, rbErr := s.MigrateToNode(prevNode, bestNode.DisplayName, bestNode.RealIP)
		s.quarantineNode(bestNode.DisplayName, 30*time.Minute)
		rollbackMsg := fmt.Sprintf("⚠️ 周度节点切换验证异常（探测失败: %s）。系统已自动启动自愈修复并回滚至原节点 [%s](%s)！回滚结果: %v",
			vErr.Error(), prevNode.DisplayName, prevNode.RealIP, rbErr)
		s.recordAudit("node.weekly_optimize_failback", prevNode.DisplayName, "failed", rollbackMsg)

		s.mu.Lock()
		s.lastOptimizeAt = &now
		s.lastOptimizeLog = rollbackMsg
		s.currentTrackedNode = prevNode.DisplayName
		s.currentTrackedIP = prevNode.RealIP
		s.mu.Unlock()

		st := s.GetStatus()
		return &st, fmt.Errorf("%s", rollbackMsg)
	}

	// Verification succeeded: edge serves all five domains and the managed A
	// records point at the new edge. Say exactly that — a still-converging
	// public resolver must not be reported as "all domains answered 200".
	verifyNote := "5 大核心公网域名均以 200 OK 正常响应"
	if !dnsConverged {
		verifyNote = "新节点边缘已 5/5 接管域名，Cloudflare 5 条 A 解析已核验指向新节点（本机递归缓存仍在过期窗口内，公网/局域网将在 TTL 内自动收敛）"
	}
	successLog := fmt.Sprintf("周度节点优选切换圆满成功！已平滑切换至更高性能节点 [%s](%s)，连接延迟 %dms，下载速度 %.1f Mbps（综合性能提升 %.1f%%）。%s，已同步迁移 %d 条隧道与 %d 条 Cloudflare 解析。",
		bestNode.DisplayName, bestNode.RealIP, best.latency, best.speed, improvementPct, verifyNote, len(migratedTunnels), dnsCount)

	s.recordAudit("node.weekly_optimize_success", bestNode.DisplayName, "success", successLog)

	s.mu.Lock()
	s.lastOptimizeAt = &now
	s.lastOptimizeLog = successLog
	s.currentTrackedNode = bestNode.DisplayName
	s.currentTrackedIP = bestNode.RealIP
	s.mu.Unlock()

	slog.Info("failover.weekly_optimize_completed", "probes", probeResults, "summary", successLog)
	st := s.GetStatus()
	return &st, nil
}

// MigrateToNode updates all affected tunnels in ChmlFrp, synchronizes Cloudflare DNS A records,
// and reloads the local FRPC daemon.
func (s *FailoverSupervisor) MigrateToNode(targetNode domain.Node, fromNodeName, fromNodeIP string) ([]domain.Tunnel, int, error) {
	chClient, err := s.getChmlFrpClient()
	if err != nil {
		return nil, 0, fmt.Errorf("failover: failed to get chmlfrp client: %w", err)
	}

	tunnels, err := s.repo.ListTunnels(repository.TunnelFilter{})
	if err != nil {
		return nil, 0, fmt.Errorf("failover: failed to list tunnels: %w", err)
	}

	var migratedTunnels []domain.Tunnel
	var updateErrs []string
	for _, t := range tunnels {
		if fromNodeName == "" || t.ChmlfrpNode == fromNodeName || t.NodeRealIP == fromNodeIP || fromNodeName == "*" {
			if t.ChmlfrpTunnelID != "" {
				updErr := chClient.UpdateTunnel(t.ChmlfrpTunnelID, t.ChmlfrpTunnelName, targetNode.DisplayName, t.LocalIP, t.Protocol, t.LocalPort, t.FullDomain, t.RemotePort)
				if updErr != nil {
					// The upstream record did NOT move. Bail out before touching
					// local state, DNS or frpc: a half-migrated node is worse
					// than no migration at all (it blackholes every domain).
					slog.Error("failover.chmlfrp_update_tunnel_error", "tunnel", t.Name, "node", targetNode.DisplayName, "error", updErr)
					updateErrs = append(updateErrs, fmt.Sprintf("%s: %v", t.Name, updErr))
					continue
				}
			}
			t.ChmlfrpNode = targetNode.DisplayName
			t.NodeRealIP = targetNode.RealIP
			_ = s.repo.UpdateTunnel(&t)
			migratedTunnels = append(migratedTunnels, t)
		}
	}
	if len(updateErrs) > 0 {
		return nil, 0, fmt.Errorf("failover: upstream rejected %d tunnel update(s) on %s: %s",
			len(updateErrs), targetNode.DisplayName, strings.Join(updateErrs, "; "))
	}
	if err := s.verifyUpstreamNode(chClient, targetNode.DisplayName, migratedTunnels); err != nil {
		return nil, 0, err
	}

	// Update Cloudflare DNS A records. This step is MANDATORY: once the tunnels
	// have moved upstream, a node whose A records still point at the old edge
	// blackholes every domain (the old edge answers "tls: unrecognized name").
	// A silent skip here is what made every weekly switch look broken.
	cfClient := s.getCloudflareClient()
	if cfClient == nil {
		return nil, 0, fmt.Errorf("failover: cloudflare client unavailable, refusing to switch to %s", targetNode.DisplayName)
	}
	if targetNode.RealIP == "" {
		return nil, 0, fmt.Errorf("failover: target node %s has no real IP, refusing to switch", targetNode.DisplayName)
	}
	dnsExpected := 0
	for _, t := range migratedTunnels {
		if t.FullDomain != "" {
			dnsExpected++
		}
	}
	dnsUpdatedCount := 0
	cfRecords, cfErr := cfClient.ListRecords()
	if cfErr != nil {
		return nil, 0, fmt.Errorf("failover: cloudflare list records: %w", cfErr)
	}
	for _, t := range migratedTunnels {
		if t.FullDomain == "" {
			continue
		}
		matched := false
		for _, rec := range cfRecords {
			if strings.EqualFold(rec.Name, t.FullDomain) && strings.EqualFold(rec.Type, "A") {
				matched = true
				proxied := t.CFProxied
				comment := rec.Comment
				if !strings.HasPrefix(strings.ToLower(comment), "ashan-frp managed:") {
					comment = "ashan-frp managed: " + t.ID
				}
				_, uErr := cfClient.UpdateDNSRecord(rec.ID, domain.DNSRecordInput{
					Type:    "A",
					Name:    t.FullDomain,
					Content: targetNode.RealIP,
					Proxied: &proxied,
					// 60s: the default "automatic" TTL is 300s, which keeps
					// resolvers (and every verification probe) pinned to the
					// old edge for minutes after a legitimate switch.
					TTL: 60,
				}, comment)
				if uErr == nil {
					dnsUpdatedCount++
					slog.Info("failover.dns_record_updated", "domain", t.FullDomain, "new_ip", targetNode.RealIP)
				} else {
					slog.Error("failover.dns_record_update_failed", "domain", t.FullDomain, "error", uErr)
				}
				break
			}
		}
		if !matched {
			slog.Error("failover.dns_record_missing", "domain", t.FullDomain)
		}
	}
	if dnsUpdatedCount < dnsExpected {
		// Compensating action: the upstream tunnels already moved, so leaving
		// them there while DNS stays on the old edge guarantees an outage.
		// Move them back before failing, keeping the chain self-consistent.
		if fromNodeName != "" && fromNodeIP != "" {
			for _, t := range migratedTunnels {
				if t.ChmlfrpTunnelID == "" {
					continue
				}
				if rbErr := chClient.UpdateTunnel(t.ChmlfrpTunnelID, t.ChmlfrpTunnelName, fromNodeName, t.LocalIP, t.Protocol, t.LocalPort, t.FullDomain, t.RemotePort); rbErr != nil {
					slog.Error("failover.upstream_compensate_failed", "tunnel", t.Name, "error", rbErr)
					continue
				}
				t.ChmlfrpNode = fromNodeName
				t.NodeRealIP = fromNodeIP
				_ = s.repo.UpdateTunnel(&t)
			}
		}
		return nil, dnsUpdatedCount, fmt.Errorf("failover: cloudflare DNS update incomplete (%d/%d records) on %s, tunnels restored to %s",
			dnsUpdatedCount, dnsExpected, targetNode.DisplayName, fromNodeName)
	}

	// Reload / restart FRPC
	if s.frpcMgr != nil && targetNode.RealIP != "" {
		user, authToken := s.getChmlFrpUserAndAuthToken()
		s.frpcMgr.Renderer().SetServer(targetNode.RealIP, 7000, user, authToken)
		allTunnels, _ := s.repo.ListTunnels(repository.TunnelFilter{})
		if rErr := s.frpcMgr.Restart(context.Background(), allTunnels); rErr != nil {
			slog.Error("failover.frpc_restart_failed", "error", rErr)
		} else {
			slog.Info("failover.frpc_restarted_successfully", "new_server", targetNode.RealIP)
		}
	}

	return migratedTunnels, dnsUpdatedCount, nil
}

// corePublicDomains are the five managed production FQDNs.
var corePublicDomains = []string{
	"drive.335356119.xyz",
	"erpnext.335356119.xyz",
	"unraid.335356119.xyz",
	"aiapi.335356119.xyz",
	"pw.335356119.xyz",
}

// VerifyPublicDomains performs active end-to-end HTTPS probing on all 5 production endpoints.
func (s *FailoverSupervisor) VerifyPublicDomains() (map[string]bool, error) {
	client := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	results := make(map[string]bool)
	var unreachable []string

	for _, d := range corePublicDomains {
		u := "https://" + d
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("User-Agent", "ashan-frp-watchdog")
		resp, err := client.Do(req)
		if err != nil || (resp.StatusCode < 200 || resp.StatusCode >= 400) {
			errMsg := "unreachable"
			if err != nil {
				errMsg = err.Error()
			} else {
				errMsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			slog.Warn("failover.domain_probe_failed", "url", u, "error", errMsg)
			results[u] = false
			unreachable = append(unreachable, fmt.Sprintf("%s (%s)", u, errMsg))
		} else {
			results[u] = true
			resp.Body.Close()
		}
	}

	if len(unreachable) > 0 {
		return results, fmt.Errorf("public domains unreachable: %s", strings.Join(unreachable, ", "))
	}
	return results, nil
}

// verifyDomainsOnNode probes the five FQDNs directly against a specific edge IP
// (SNI + Host preserved). This proves the edge really carries our tunnels
// without depending on DNS, so a legitimate switch is never rolled back just
// because a resolver still caches the previous A record.
func (s *FailoverSupervisor) verifyDomainsOnNode(nodeIP string) error {
	if nodeIP == "" {
		return fmt.Errorf("edge verification: empty node IP")
	}
	client := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 5 * time.Second}
				return d.DialContext(ctx, network, net.JoinHostPort(nodeIP, "443"))
			},
		},
	}
	defer client.CloseIdleConnections()

	var failed []string
	for _, d := range corePublicDomains {
		req, _ := http.NewRequest("GET", "https://"+d+"/", nil)
		req.Host = d
		req.Header.Set("User-Agent", "ashan-frp-edge-probe")
		resp, err := client.Do(req)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", d, err))
			continue
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code < 200 || code >= 400 {
			failed = append(failed, fmt.Sprintf("%s (HTTP %d)", d, code))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("edge %s does not serve: %s", nodeIP, strings.Join(failed, ", "))
	}
	return nil
}

// verifyManagedDNSRecords asserts at the source of truth (Cloudflare API) that
// every managed A record already points at targetIP. Public probes can lag by
// minutes when a recursive resolver cached the previous answer, so the record
// content — not the resolver's opinion — decides whether DNS was really moved.
func (s *FailoverSupervisor) verifyManagedDNSRecords(targetIP string) error {
	cf := s.getCloudflareClient()
	if cf == nil {
		return fmt.Errorf("cloudflare client unavailable")
	}
	recs, err := cf.ListRecords()
	if err != nil {
		return fmt.Errorf("cloudflare list records: %w", err)
	}
	var bad []string
	for _, d := range corePublicDomains {
		found := false
		for _, r := range recs {
			if strings.EqualFold(r.Name, d) && strings.EqualFold(r.Type, "A") {
				found = true
				if r.Content != targetIP {
					bad = append(bad, fmt.Sprintf("%s=%s", d, r.Content))
				}
			}
		}
		if !found {
			bad = append(bad, d+" missing")
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("managed A records not on %s: %s", targetIP, strings.Join(bad, ", "))
	}
	return nil
}

// waitForVerifiedDomains is the single verdict after a migration. Phase 1 waits
// for the new edge to actually register and serve all five domains (no DNS
// dependency). Phase 2 then waits for public DNS to converge on the new A
// records — managed records now use a 60s TTL, so this normally takes under a
// minute, while the overall budget tolerates slow recursive resolvers.
func (s *FailoverSupervisor) waitForVerifiedDomains(nodeIP string, timeout time.Duration) (map[string]bool, bool, error) {
	edgeDeadline := time.Now().Add(45 * time.Second)
	var edgeErr error
	for {
		edgeErr = s.verifyDomainsOnNode(nodeIP)
		if edgeErr == nil {
			break
		}
		if time.Now().After(edgeDeadline) {
			return nil, false, fmt.Errorf("edge verification failed: %w", edgeErr)
		}
		time.Sleep(3 * time.Second)
	}
	slog.Info("failover.edge_verified", "node_ip", nodeIP, "domains", len(corePublicDomains))

	deadline := time.Now().Add(timeout)
	var results map[string]bool
	var err error
	for {
		results, err = s.VerifyPublicDomains()
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if err == nil {
		return results, true, nil
	}
	// The edge serves every domain; the only open question is whether DNS was
	// actually moved. A stale local resolver cache is not a broken switch — but
	// an un-moved record is. Ask Cloudflare directly.
	if dnsErr := s.verifyManagedDNSRecords(nodeIP); dnsErr != nil {
		return results, false, err
	}
	slog.Warn("failover.public_dns_pending_local_cache",
		"node_ip", nodeIP,
		"detail", "managed A records already point at the new edge; public probe still served a cached answer",
		"probe_error", err.Error())
	return results, false, nil
}

// waitForPublicDomains polls the five production endpoints until they all
// answer or the timeout expires (DNS-based only; see waitForVerifiedDomains for
// the post-migration verdict).
func (s *FailoverSupervisor) waitForPublicDomains(timeout time.Duration) (map[string]bool, error) {
	deadline := time.Now().Add(timeout)
	var results map[string]bool
	var err error
	for {
		results, err = s.VerifyPublicDomains()
		if err == nil || time.Now().After(deadline) {
			return results, err
		}
		time.Sleep(3 * time.Second)
	}
}


// frpcFailureStreak reports whether the local frpc keeps dying right after
// start. Three short-lived runs spanning at least two minutes mean the
// configured server cannot carry our tunnels, no matter what the node probes
// say — retrying forever is exactly the deadlock this guard removes.
func (s *FailoverSupervisor) frpcFailureStreak() bool {
	if s.frpcMgr == nil {
		return false
	}
	count, since, _ := s.frpcMgr.FailureStats()
	if count < 3 || since.IsZero() {
		return false
	}
	return time.Since(since) >= 2*time.Minute
}

// frpControlPortReachable reports whether a ChmlFrp node accepts FRPS control
// connections on port 7000. Many nodes answer on 80/443 while their FRPS is
// down, so this check alone is not enough — see nodeCarriesTunnels.
func frpControlPortReachable(ip string) bool {
	return tcpPortOpen(ip, 7000, 3*time.Second)
}

func tcpPortOpen(ip string, port int, timeout time.Duration) bool {
	if ip == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// tlsFrontendAlive reports whether the node's HTTPS frontend actually answers
// a TLS handshake. A hung frontend still completes the TCP handshake and then
// stays silent forever, which silently blackholes every https tunnel on that
// node.
func tlsFrontendAlive(ip string) bool {
	return tlsPortAnswers(ip, 443)
}

func tlsPortAnswers(ip string, port int) bool {
	if ip == "" {
		return false
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)), &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "ashan-frp-probe.invalid",
	})
	if err == nil {
		_ = conn.Close()
		return true
	}
	// A TLS alert (e.g. "unrecognized name") still proves the frontend is alive.
	return strings.Contains(strings.ToLower(err.Error()), "unrecognized name")
}

// nodeCarriesTunnels is the minimum bar for a node to be a failover candidate:
// FRPS control port open AND the HTTPS frontend answering.
func nodeCarriesTunnels(ip string) bool {
	return frpControlPortReachable(ip) && tlsFrontendAlive(ip)
}

func (s *FailoverSupervisor) recordAudit(action, resourceID, outcome, details string) {
	_ = s.repo.CreateAuditLog(&domain.AuditLog{
		ID:           domain.NewID("aud"),
		AccountID:    "system",
		AccountName:  "FailoverSupervisor",
		Action:       action,
		ResourceType: "node",
		ResourceID:   resourceID,
		Outcome:      outcome,
		DetailJSON:   details,
	})
}

// verifyUpstreamNode re-reads the upstream tunnel list and confirms that the
// migration really happened. ChmlFrp has silently rejected moves before
// (remoteport on https tunnels, "该节点禁止建站"), which left DNS and frpc pointing
// at a node hosting nothing.
func (s *FailoverSupervisor) verifyUpstreamNode(chClient *chmlfrp.Client, targetNode string, tunnels []domain.Tunnel) error {
	if len(tunnels) == 0 {
		return nil
	}
	remote, err := chClient.GetTunnels()
	if err != nil {
		return fmt.Errorf("failover: cannot verify migration on %s: %w", targetNode, err)
	}
	byName := make(map[string]string, len(remote))
	for _, rt := range remote {
		byName[strings.TrimPrefix(rt.GetName(), "[ashan-frp]")] = rt.Node
	}
	var stuck []string
	for _, t := range tunnels {
		got, ok := byName[t.Name]
		if !ok {
			stuck = append(stuck, t.Name+"(missing upstream)")
			continue
		}
		if got != "" && got != targetNode {
			stuck = append(stuck, fmt.Sprintf("%s(still on %s)", t.Name, got))
		}
	}
	if len(stuck) > 0 {
		return fmt.Errorf("failover: migration to %s incomplete: %s", targetNode, strings.Join(stuck, "; "))
	}
	return nil
}

func (s *FailoverSupervisor) getChmlFrpClient() (*chmlfrp.Client, error) {
	token := ""
	cred, cErr := s.repo.FindCredentialByProvider("chmlfrp")
	if cErr == nil && cred != nil && cred.EncryptedSecret != "" {
		if dec, decErr := security.Decrypt(cred.EncryptedSecret, s.key); decErr == nil {
			oauthMgr := chmlfrp.NewOAuth2Manager()
			activeToken, updatedPayload, refreshed, refErr := oauthMgr.EnsureValidToken(dec)
			if refErr != nil {
				// A revoked/rotated refresh token cannot be refreshed away, and
				// that is exactly how the multi-day outage started: re-authorize
				// headlessly instead of waiting for a human to click a link.
				if data, aErr := service.AutoLoginChmlFrp(s.repo, s.key); aErr == nil {
					activeToken = data.AccessToken
				} else {
					slog.Error("failover.auto_login_failed", "error", aErr)
				}
			}
			if refreshed && len(updatedPayload) > 0 {
				if enc, encErr := security.Encrypt(updatedPayload, s.key); encErr == nil {
					cred.EncryptedSecret = enc
					now := time.Now()
					cred.UpdatedAt = now
					cred.LastVerifiedAt = &now
					_ = s.repo.UpsertCredential(cred)
				}
			}
			if activeToken != "" {
				token = activeToken
			} else {
				token = string(dec)
			}
		}
	}
	if token == "" {
		return nil, fmt.Errorf("no chmlfrp credential configured")
	}
	return chmlfrp.NewClient("token", token), nil
}

func (s *FailoverSupervisor) getCloudflareClient() *cloudflare.Client {
	cf, err := s.repo.FindCredentialByProvider("cloudflare")
	if err != nil || cf == nil || cf.EncryptedSecret == "" {
		return nil
	}
	rawSecret, err := security.Decrypt(cf.EncryptedSecret, s.key)
	if err != nil {
		return nil
	}
	zone := cf.ZoneID
	if zone == "" {
		zone = cf.Identifier
	}
	return cloudflare.NewClientWithCredentials(cloudflare.Credentials{
		AuthMethod: cf.AuthMethod,
		Secret:     string(rawSecret),
		Email:      cf.AccountEmail,
	}, zone)
}

func (s *FailoverSupervisor) getChmlFrpUserAndAuthToken() (string, string) {
	user := ""
	authToken := "ChmlFrpToken"
	if cred, err := s.repo.FindCredentialByProvider("chmlfrp"); err == nil && cred != nil && cred.EncryptedSecret != "" {
		if rawSecret, err := security.Decrypt(cred.EncryptedSecret, s.key); err == nil {
			var tokenData struct {
				AccessToken string `json:"access_token"`
				UserToken   string `json:"user_token"`
			}
			if json.Unmarshal(rawSecret, &tokenData) == nil {
				if tokenData.UserToken != "" {
					user = tokenData.UserToken
				}
				if user == "" && tokenData.AccessToken != "" {
					client := chmlfrp.NewClient("token", tokenData.AccessToken)
					if uToken, err := client.GetUserInfo(); err == nil && uToken != "" {
						user = uToken
					}
				}
			}
		}
	}
	return user, authToken
}
