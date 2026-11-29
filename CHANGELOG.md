# Changelog

All notable changes to the Ashan FRP project will be documented in this file.

## [Unreleased]

### Fixed
- **Node switching is now verified end-to-end instead of best-effort**: candidates must pass a TCP dial to FRPS `7000` *and* a real TLS handshake on `443`; ranked candidates are tried one by one, and a switch is only committed after all five public domains answer. A candidate that fails migration or public verification is rolled back and quarantined for 30 minutes so the next failover never retries the same dead end.
- **frpc crash loop now forces a node switch**: the manager counts consecutive short-lived frpc runs (`FailureStats`), and the supervisor rotates away after 3 failures spanning two minutes even when node probes still pass. This is the exact deadlock that previously kept a dead node in place for three days.
- **FRPC proxy flags desync after node migration**: `UpdateTunnel` writes `encryption=false` / `compression=false` to ChmlFrp while the local renderer hardcoded `true`. After any node migration the strict nodes rejected every proxy with `客户端代理参数错误，配置文件与记录不匹配`, so a "successful" failover produced a dead tunnel. The renderer now emits `false/false`, matching the upstream record by construction.
- **Failover candidates could not carry tunnels**: `ExecuteFailover` and `OptimizeWeeklyBestNode` scored candidates purely by port 80 throughput/latency, so nodes whose FRPS control port (7000) was closed (but 80/443 open) were selected and became dead ends. Both paths now require a successful TCP dial to `7000` before a node can be scored.
- **Health probe masked a dead node indefinitely**: the active-node probe fell back to port 80 and to the upstream `online` flag, so a node whose FRPS was refusing connections still reported `tracked_node_online=true`, `continuous_offline_min=0`, and no failover ever fired. The probe now relies exclusively on port `7000`.
- **Weekly switch verified before the tunnel was ready**: post-migration verification slept a fixed 2 seconds and then rolled back on the first failure. It now polls the five public domains for up to 45 seconds before declaring the switch broken.

### Security
- **Private LAN IP HSTS Anti-Contamination Guard**: Implemented strict safety guard in `internal/integration/onepanel/client.go` to forbid binding private intranet IPs (`192.168.x.x`, `10.x.x.x`, `172.16~31.x.x`) to SSL-enabled proxy websites. Previously, 1Panel automatically injected `add_header Strict-Transport-Security "max-age=31536000; includeSubDomains"` into sites bound to `192.168.8.11`, which caused Chromium/Edge browsers to permanently record HSTS for the entire host/IP, irreversibly redirecting (307) all subsequent LAN requests to pure HTTP Docker containers (`:8666`, `:6888`, `:30`, `:3333`) to HTTPS and breaking access with `ERR_SSL_PROTOCOL_ERROR`.
- **Strict DNS Record Protection**: Strictly enforce that only Cloudflare DNS records created/managed by ashan-frp (records with comments starting with `ashan-frp managed:`) can ever be deleted or updated through the API or UI. Deletion or update of native, 1Panel, or other pre-existing Cloudflare DNS records is forbidden with HTTP 403 `ERR_NOT_MANAGED`. Tunnel deprovisioning in worker runner skips deleting DNS records if their comment does not match the `ashan-frp managed:` prefix.

### Fixed
- **1Panel Reverse Proxy Public Domain Propagation**: Fixed `provisionTunnel` in `internal/worker/runner.go` to pass the external full domain (`fd`, e.g. `drive.335356119.xyz`) as the website's `primaryDomain` and domain binding instead of defaulting to LAN host IP. Updated `scripts/onepanel_tool.py` and `scripts/onepanel_mcp.py` accordingly.

### Added
- **1Panel v2 Custom-Port Reverse Proxy & SSL Integration**: Upgraded the `onepanel` Go integration client to the official 1Panel v2 API contract (`POST /api/v2/websites`, `POST /api/v2/websites/del`, `POST /api/v2/websites/ssl`, `POST /api/v2/websites/search`, `GET /api/v2/dashboard/base/os`) using dynamic HMAC-MD5 timestamp signature authentication (`1Panel-Token: md5("1panel" + KEY + ts)`). Added dedicated custom-port reverse proxy support (`192.168.8.11:3000X`) with Let's Encrypt ACME DNS automation to coordinate with ChmlFrp HTTPS tunnels cleanly without port 443 contention.
- **1Panel Operations Scripts & MCP Integration**: Added `scripts/onepanel_mcp.py` (native Model Context Protocol server exposing 1Panel proxy, website, SSL, and system inspection tools) and `scripts/onepanel_tool.py` (CLI management tool for terminal operations) into the repository. Documented the entire proxy port coordination strategy in `docs/specs/ashan-frp/research/1panel-custom-port-reverse-proxy.md`.
- **Strict DNS Guard Verification & Test Harness**: Added unit tests in `internal/http/handlers/dns_test.go` and `internal/worker/runner_test.go` verifying negative and positive cases for DNS update, delete, and tunnel deprovisioning. Added `CLOUDFLARE_API_BASE` test hook in `internal/integration/cloudflare/client.go` to support offline end-to-end integration testing. Added frontend assertion in `internal/web/app.test.mjs` verifying delete action restriction.
- **Admin Authentication & Session Gate (UI)**: Integrated `/api/v1/auth/session`, `/api/v1/auth/login`, and `/api/v1/auth/logout`. Displays login modal when unauthenticated, and shows current administrator session with logout option in the header.
- **Cloudflare DNS Management (UI)**: Connected the Cloudflare DNS page (`activePage === 'dns'`) to `/api/v1/dns/records`. Implemented record listing, origin tag recognition (`ashan-frp managed`, `1panel`, `原生保护`), claim/unclaim operations with native record protection, record deletion, and custom record creation modal.
- **Auto-Provisioning & Provision Action (UI)**: Added auto-provisioning dispatch (`POST /api/v1/tunnels/:id/provision`) upon creating/editing tunnels, along with an explicit `⚡ 部署` button on both Control Center and Tunnels tables.
- **FRPC Runtime Observability (UI)**: Added live terminal log viewer (`GET /api/v1/frpc/logs`) with 500-line tail and refresh action, plus collapsible active config viewer (`GET /api/v1/frpc/config`) displaying generated `frpc.toml`.
- **Protocol-Adaptive Tunnel Modal (UI)**: Made `subdomain` input required only for HTTP/HTTPS tunnels; made remote port input required only for TCP/UDP tunnels. Added live endpoint preview to prevent misconfiguration.
- **Cloudflare Credential Auto-Detection**: Added the authenticated `POST /api/v1/settings/integrations/cloudflare/configure` flow. It distinguishes scoped API Tokens from Global API Keys, requests the account email for Global Key headers, discovers accessible Zones, auto-selects a single Zone, asks the user to select among multiple Zones, validates DNS read access, and atomically saves the verified secret plus Zone metadata.
- **Personal Settings Secret Display**: The authenticated single-admin Settings Center now intentionally returns and displays full Cloudflare and ChmlFrp secrets in plaintext with `Cache-Control: no-store`; encrypted-at-rest storage and log/audit redaction remain mandatory.
- **Settings Center (UI)**: Restored the complete Settings Center with automatic interactive credential mapping.
- **ChmlFrp OAuth Integration (UI)**: Implemented automated device-code based OAuth login for ChmlFrp. It features a one-click authorization pop-up and backend polling to automatically exchange tokens, eliminating manual copying.
- **Permanent Status Cards (UI)**: Added persistent Cloudflare and ChmlFrp service connection status badges to the bottom of the left sidebar for real-time upstream tracking.
- **Dynamic Node Filtering**: Added `webSupported` smart calculation evaluating `HTTP/HTTPS` ports and notes text to filter Nodes specifically built for web proxies ("🌐 只看支持建站节点").
- **Unauthenticated Alert Banners**: Added immediate frontend awareness for invalid or missing ChmlFrp tokens alongside quick-jump links.

### Changed
- **Embedded UI Rendering Performance**: Replaced translucent backdrop-blur panels, header, cards, and modal layers with opaque dark surfaces. This avoids repeated GPU backdrop recomposition during native select and modal interactions while preserving the existing visual hierarchy.
- **Embedded UI Cache Busting**: The Vite production build now appends reproducible SHA-256 content hashes to embedded JavaScript and CSS URLs so browser caches cannot retain stale control logic after an upgrade.
- **Frontend Architecture Rewrite**: Fully migrated the legacy static HTML frontend to a modern responsive **Vue 3 + Tailwind CSS** SPA setup, bundled by Vite and embedded efficiently into the single Go binary.
- **Navigation Redesign**: Restructured the sidebar navigation tree. Nested `Tunnels` and `Nodes` under the `🔌 ChmlFrp Platform` section, and rebranded `Daemon` to `⚙️ FRPC 进程`.
- **Node Synchronous IP Resolution**: ChmlFrp nodes using domain name endpoints are now actively resolved to IPv4 locally using `net.LookupHost` with fallback to `nodeinfo` API for enhanced stability.
- **V2 Apifox Contract Alignment**: Restructured SQLite mapping and frontend rendering logic to adhere to the latest V2 camelCase JSON tags from ChmlFrp (e.g. `tunnelID`, `tunnelName`, `localIP`).
- **Uptime Kuma Style UI Forms**: Integrated Uptime-Kuma-style `.form-select` dropdown aesthetics, SVG arrows, ring focus effects, and `<optgroup>` categorizations for polished form interaction.

### Fixed
- **Repository Find Methods Nil Error Return**: Fixed `FindAccountByLogin`, `FindAccountByID`, `FindAuthTokenByHash`, `FindTunnelByID`, `FindTunnelByDomain`, `FindTunnelByName`, `FindJobByID`, `FindCredentialByProvider`, and `FindSyncStateByLocal` returning non-nil pointers to empty structs on record-not-found errors, which caused `existing != nil` checks (such as tunnel duplicate checks and ChmlFrp sync updates) to spuriously fail.
- Fixed unauthenticated ChmlFrp warning banner button routing to 'dns' instead of 'settings'.
- **Settings Save Contract**: The Vue settings form now uses the backend's `PATCH /api/v1/settings` contract instead of the unsupported `PUT` method and resubmits the complete settings snapshot to avoid resetting unrelated sections.
- **Credential Storage Boundary**: Removed the second raw integration-settings write that could persist submitted provider secrets in plaintext; Cloudflare secrets now enter SQLite only through encrypted credential storage after verification.
- **Credential Response Boundary**: Limited plaintext provider secrets to the authenticated settings snapshot and successful Cloudflare configure response; generic settings PATCH and Cloudflare verification responses remain secret-free.
- **Cloudflare Zone Discovery**: Paginate the full accessible Zone list instead of silently stopping after the first 50 Zones.
- **Cloudflare Zone Recognition**: Fixed a JSON property mapping bug in the frontend (`res.data.zones`) that prevented Cloudflare Zones from correctly populating the dropdown when verifying valid API Tokens.
- **Node WebSupported Flags**: Updated ChmlFrp node parsing logic to align with V2 API changes (where the `wed` field is deprecated), dynamically evaluating `web_supported` via port flags and nodegroup mapping.
- **Node IP Resolution Accuracy**: Improved node real IP retrieval to robustly resolve `{name}.ip.chmlfrp.cn` via DNS, addressing V2 API's omission of direct IP strings.
- Fixed ChmlFrp node IPs failing to load when node domains are not directly returned as IP strings.
- Fixed trailing whitespace and Vite hot-reload styling artifacts causing `verify.ps1` CI checks to fail.
