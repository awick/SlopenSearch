// Package cluster implements multi-node identity, peer discovery over a
// separate authenticated transport port, Raft-style term/vote cluster-manager
// election, quorum tracking, and live node membership.
package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"slopensearch/internal/model"
	"slopensearch/internal/wildcard"
)

// NodeInfo describes one node in the cluster.
type NodeInfo struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Roles         []string          `json:"roles"`
	Attrs         map[string]string `json:"attrs"`
	HTTPAddr      string            `json:"http_addr"`
	TransportAddr string            `json:"transport_addr"`
	ClusterName   string            `json:"cluster_name"`
}

func (n NodeInfo) HasRole(role string) bool {
	if role == "master" {
		role = "cluster_manager"
	}
	return slices.Contains(n.Roles, role)
}

func (n NodeInfo) RoleLetters() string {
	var b strings.Builder
	if n.HasRole("data") {
		b.WriteByte('d')
	}
	if n.HasRole("ingest") {
		b.WriteByte('i')
	}
	if n.HasRole("cluster_manager") {
		b.WriteByte('m')
	}
	if n.HasRole("remote_cluster_client") {
		b.WriteByte('r')
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// VotingExclusion records a node excluded from the voting configuration.
type VotingExclusion struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

// Snapshot is an immutable point-in-time view of the cluster topology.
type Snapshot struct {
	MultiNode              bool
	ClusterName            string
	ClusterUUID            string
	Term                   int64
	ManagerID              string
	HasQuorum              bool
	Local                  NodeInfo
	Nodes                  []NodeInfo
	LastCommittedConfig    []string
	LastAcceptedConfig     []string
	VotingConfigExclusions []VotingExclusion
}

func (s Snapshot) DataNodeCount() int {
	return len(s.DataNodes())
}

func (s Snapshot) DataNodes() []NodeInfo {
	out := make([]NodeInfo, 0, len(s.Nodes))
	for _, node := range s.Nodes {
		if node.HasRole("data") {
			out = append(out, node)
		}
	}
	return out
}

func (s Snapshot) NodeByID(id string) (NodeInfo, bool) {
	for _, n := range s.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return NodeInfo{}, false
}

// SelectNodes applies OpenSearch's sequential node selector syntax to nodes.
func SelectNodes(nodes []NodeInfo, localID, managerID, selector string) []NodeInfo {
	if selector == "" {
		return append([]NodeInfo{}, nodes...)
	}
	selected := map[string]bool{}
	byID := make(map[string]NodeInfo, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	for _, raw := range strings.Split(selector, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		switch tok {
		case "_all", "*":
			for _, n := range nodes {
				selected[n.ID] = true
			}
			continue
		case "_local":
			if _, ok := byID[localID]; ok {
				selected[localID] = true
			}
			continue
		case "_cluster_manager", "_master":
			if managerID != "" {
				if _, ok := byID[managerID]; ok {
					selected[managerID] = true
				}
			}
			continue
		}
		if idx := strings.IndexByte(tok, ':'); idx > 0 {
			k, v := tok[:idx], tok[idx+1:]
			if v == "true" || v == "false" {
				want := v == "true"
				switch k {
				case "cluster_manager", "master", "data", "ingest", "remote_cluster_client":
					for _, n := range nodes {
						if n.HasRole(k) {
							if want {
								selected[n.ID] = true
							} else {
								delete(selected, n.ID)
							}
						}
					}
					continue
				}
			}
			for _, n := range nodes {
				if n.Attrs[k] == v {
					selected[n.ID] = true
				}
			}
			continue
		}
		if strings.HasPrefix(tok, "_") {
			continue
		}
		for _, n := range nodes {
			if n.ID == tok || n.Name == tok || (strings.ContainsAny(tok, "*?") && (wildcard.Match(tok, n.ID) || wildcard.Match(tok, n.Name))) {
				selected[n.ID] = true
			}
		}
	}
	out := make([]NodeInfo, 0, len(selected))
	for _, n := range nodes {
		if selected[n.ID] {
			out = append(out, n)
		}
	}
	return out
}

// Config configures a node's cluster membership and transport.
type Config struct {
	DataDir             string
	InMemory            bool
	ClusterName         string
	NodeName            string
	Roles               []string
	Attrs               map[string]string
	HTTPAddr            string
	TransportAddr       string
	TransportToken      string
	SeedHosts           []string
	InitialManagerNodes []string
}

// ConfigFromEnv loads cluster settings from environment variables.
func ConfigFromEnv(httpAddr, dataDir string, inMemory bool) Config {
	clusterName := strings.TrimSpace(os.Getenv("SLOP_CLUSTER_NAME"))
	if clusterName == "" {
		clusterName = model.ClusterName
	}
	nodeName := strings.TrimSpace(os.Getenv("SLOP_NODE_NAME"))
	if nodeName == "" {
		nodeName = model.NodeName
	}
	roles := []string{"cluster_manager", "data", "ingest", "remote_cluster_client"}
	if raw := strings.TrimSpace(os.Getenv("SLOP_NODE_ROLES")); raw != "" {
		roles = nil
		for _, r := range strings.Split(raw, ",") {
			r = strings.TrimSpace(r)
			if r != "" {
				roles = append(roles, r)
			}
		}
	}
	attrs := map[string]string{}
	if raw := strings.TrimSpace(os.Getenv("SLOP_NODE_ATTRS")); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			if k, v, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && k != "" {
				attrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	transportPort := strings.TrimSpace(os.Getenv("SLOP_TRANSPORT_PORT"))
	transportHost := strings.TrimSpace(os.Getenv("SLOP_TRANSPORT_HOST"))
	if transportHost == "" {
		transportHost = "127.0.0.1"
	}
	transportAddr := ""
	if transportPort != "" {
		transportAddr = net.JoinHostPort(transportHost, transportPort)
	}
	var seeds []string
	if raw := strings.TrimSpace(os.Getenv("SLOP_SEED_HOSTS")); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				seeds = append(seeds, s)
			}
		}
	}
	var initial []string
	if raw := strings.TrimSpace(os.Getenv("SLOP_INITIAL_CLUSTER_MANAGER_NODES")); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				initial = append(initial, s)
			}
		}
	}
	return Config{
		DataDir:             dataDir,
		InMemory:            inMemory,
		ClusterName:         clusterName,
		NodeName:            nodeName,
		Roles:               roles,
		Attrs:               attrs,
		HTTPAddr:            httpAddr,
		TransportAddr:       transportAddr,
		TransportToken:      os.Getenv("SLOP_TRANSPORT_TOKEN"),
		SeedHosts:           seeds,
		InitialManagerNodes: initial,
	}
}

type persistedMeta struct {
	NodeID                 string            `json:"node_id"`
	ClusterUUID            string            `json:"cluster_uuid"`
	Term                   int64             `json:"term"`
	VotedFor               string            `json:"voted_for"`
	LastCommittedConfig    []string          `json:"last_committed_config"`
	LastAcceptedConfig     []string          `json:"last_accepted_config"`
	VotingConfigExclusions []VotingExclusion `json:"voting_config_exclusions"`
	OpSeq                  int64             `json:"op_seq"`
}

type replicatedOp struct {
	Seq int64        `json:"seq"`
	Req forwardedReq `json:"req"`
}

// Manager runs discovery, election, and transport for one node.
type Manager struct {
	cfg          Config
	metaPath     string
	client       *http.Client
	srv          *http.Server
	cancel       context.CancelFunc
	localHandler http.Handler

	mu               sync.Mutex
	local            NodeInfo
	clusterUUID      string
	term             int64
	votedFor         string
	managerID        string
	hasQuorum        bool
	lastLeaderPing   time.Time
	electionTimeout  time.Duration
	peers            map[string]NodeInfo // keyed by node ID
	peerSeen         map[string]time.Time
	committedConfig  []string
	acceptedConfig   []string
	votingExclusions []VotingExclusion
	opSeq            int64
	opLog            []replicatedOp
	syncingOpLog     bool
	onNodeLeft       func(string)
	onNodeJoined     func(string)
	decomAttr        string
	decomValue       string
	detached         bool
}

func randomNodeID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func randomElectionTimeout() time.Duration {
	n, _ := rand.Int(rand.Reader, big.NewInt(400))
	return time.Duration(250+n.Int64()) * time.Millisecond
}

// New creates a Manager (in single-node mode when TransportAddr is empty).
func New(cfg Config) (*Manager, error) {
	multi := cfg.TransportAddr != ""
	metaPath := ""
	if !cfg.InMemory && cfg.DataDir != "" {
		metaPath = filepath.Join(cfg.DataDir, "node_meta.json")
	}
	var meta persistedMeta
	if metaPath != "" {
		if raw, err := os.ReadFile(metaPath); err == nil {
			_ = json.Unmarshal(raw, &meta)
		}
	}
	if meta.NodeID == "" {
		if multi {
			meta.NodeID = randomNodeID()
		} else {
			meta.NodeID = model.NodeID
		}
	}
	if meta.ClusterUUID == "" {
		if multi {
			meta.ClusterUUID = "_na_"
		} else {
			meta.ClusterUUID = model.ClusterUUID
		}
	}
	if !multi && meta.Term == 0 {
		meta.Term = 1
	}
	local := NodeInfo{
		ID:            meta.NodeID,
		Name:          cfg.NodeName,
		Roles:         append([]string{}, cfg.Roles...),
		Attrs:         mapsClone(cfg.Attrs),
		HTTPAddr:      cfg.HTTPAddr,
		TransportAddr: cfg.TransportAddr,
		ClusterName:   cfg.ClusterName,
	}
	m := &Manager{
		cfg:              cfg,
		metaPath:         metaPath,
		client:           &http.Client{Timeout: 800 * time.Millisecond},
		local:            local,
		clusterUUID:      meta.ClusterUUID,
		term:             meta.Term,
		votedFor:         meta.VotedFor,
		committedConfig:  meta.LastCommittedConfig,
		acceptedConfig:   meta.LastAcceptedConfig,
		votingExclusions: meta.VotingConfigExclusions,
		opSeq:            meta.OpSeq,
		peers:            map[string]NodeInfo{local.ID: local},
		peerSeen:         map[string]time.Time{local.ID: time.Now()},
		lastLeaderPing:   time.Now(),
		electionTimeout:  randomElectionTimeout(),
	}
	if !multi {
		m.managerID = local.ID
		m.hasQuorum = true
		if local.HasRole("cluster_manager") && len(m.committedConfig) == 0 {
			m.committedConfig = []string{local.ID}
			m.acceptedConfig = []string{local.ID}
		}
	} else {
		if len(cfg.SeedHosts) == 0 && len(cfg.InitialManagerNodes) == 0 && local.HasRole("cluster_manager") {
			if m.clusterUUID == "" || m.clusterUUID == "_na_" {
				m.clusterUUID = randomNodeID()
			}
			if m.term == 0 {
				m.term = 1
			}
			m.managerID = local.ID
			m.votedFor = local.ID
			m.hasQuorum = true
			if len(m.committedConfig) == 0 {
				m.committedConfig = []string{local.ID}
				m.acceptedConfig = []string{local.ID}
			}
		}
		_ = m.saveMetaLocked()
	}
	return m, nil
}

func mapsClone(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (m *Manager) saveMetaLocked() error {
	if m.metaPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.metaPath), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(persistedMeta{
		NodeID:                 m.local.ID,
		ClusterUUID:            m.clusterUUID,
		Term:                   m.term,
		VotedFor:               m.votedFor,
		LastCommittedConfig:    m.committedConfig,
		LastAcceptedConfig:     m.acceptedConfig,
		VotingConfigExclusions: m.votingExclusions,
		OpSeq:                  m.opSeq,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.metaPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.metaPath)
}

// SetLocalHandler wires the node's REST handler so replicated and forwarded
// writes from peers can execute locally.
func (m *Manager) SetLocalHandler(h http.Handler) {
	m.localHandler = h
}

// SetNodeCallbacks registers hooks fired when a peer leaves or joins.
func (m *Manager) SetNodeCallbacks(onLeft, onJoined func(string)) {
	m.mu.Lock()
	m.onNodeLeft = onLeft
	m.onNodeJoined = onJoined
	m.mu.Unlock()
}

// Start launches the transport listener and background discovery/election loop
// when multi-node mode is enabled.
func (m *Manager) Start() error {
	if m.cfg.TransportAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", m.cfg.TransportAddr)
	if err != nil {
		return fmt.Errorf("transport listen %s: %w", m.cfg.TransportAddr, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_transport/hello", m.authWrap(m.handleHello))
	mux.HandleFunc("/_transport/vote", m.authWrap(m.handleVote))
	mux.HandleFunc("/_transport/heartbeat", m.authWrap(m.handleHeartbeat))
	mux.HandleFunc("/_transport/apply", m.authWrap(m.handleApply))
	mux.HandleFunc("/_transport/forward", m.authWrap(m.handleForward))
	mux.HandleFunc("/_transport/oplog", m.authWrap(m.handleOpLog))
	m.srv = &http.Server{Handler: mux}
	go func() { _ = m.srv.Serve(ln) }()

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	go m.loop(ctx)
	return nil
}

// Stop shuts down the transport listener and background loop.
func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = m.srv.Shutdown(ctx)
	}
}

// Snapshot returns a consistent view of the current cluster topology.
func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	nodes := make([]NodeInfo, 0, len(m.peers))
	for _, n := range m.peers {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	committed := append([]string{}, m.committedConfig...)
	accepted := append([]string{}, m.acceptedConfig...)
	excl := append([]VotingExclusion{}, m.votingExclusions...)
	if committed == nil {
		committed = []string{}
	}
	if accepted == nil {
		accepted = []string{}
	}
	if excl == nil {
		excl = []VotingExclusion{}
	}
	return Snapshot{
		MultiNode:              m.cfg.TransportAddr != "",
		ClusterName:            m.cfg.ClusterName,
		ClusterUUID:            m.clusterUUID,
		Term:                   m.term,
		ManagerID:              m.managerID,
		HasQuorum:              m.hasQuorum,
		Local:                  m.local,
		Nodes:                  nodes,
		LastCommittedConfig:    committed,
		LastAcceptedConfig:     accepted,
		VotingConfigExclusions: excl,
	}
}

func (m *Manager) authWrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if m.cfg.TransportToken != "" {
			got := r.Header.Get("X-Slop-Transport-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(m.cfg.TransportToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

type helloResp struct {
	Node        NodeInfo `json:"node"`
	ClusterUUID string   `json:"cluster_uuid"`
	Term        int64    `json:"term"`
	ManagerID   string   `json:"manager_id"`
	NodeCount   int      `json:"node_count"`
}

func (m *Manager) handleHello(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	if m.detached {
		m.mu.Unlock()
		http.Error(w, "decommissioned", http.StatusServiceUnavailable)
		return
	}
	resp := helloResp{
		Node:        m.local,
		ClusterUUID: m.clusterUUID,
		Term:        m.term,
		ManagerID:   m.managerID,
		NodeCount:   len(m.peers),
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// ProbeRemote queries a remote cluster node's transport /_transport/hello
// endpoint and returns its HTTP address and cluster node count if reachable.
func (m *Manager) ProbeRemote(transportAddr string) (httpAddr string, nodeCount int, ok bool) {
	var resp helloResp
	if !m.doRPC(http.MethodGet, transportAddr, "/_transport/hello", nil, &resp) {
		return "", 0, false
	}
	if resp.Node.HTTPAddr == "" {
		return "", 0, false
	}
	nc := resp.NodeCount
	if nc < 1 {
		nc = 1
	}
	return resp.Node.HTTPAddr, nc, true
}

type voteReq struct {
	Term          int64  `json:"term"`
	CandidateID   string `json:"candidate_id"`
	CandidateName string `json:"candidate_name"`
	ClusterName   string `json:"cluster_name"`
}

type voteResp struct {
	Term        int64 `json:"term"`
	VoteGranted bool  `json:"vote_granted"`
}

func (m *Manager) handleVote(w http.ResponseWriter, r *http.Request) {
	var req voteReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.ClusterName != m.cfg.ClusterName || !m.local.HasRole("cluster_manager") {
		_ = json.NewEncoder(w).Encode(voteResp{Term: m.term, VoteGranted: false})
		return
	}
	if req.Term > m.term {
		m.term = req.Term
		m.votedFor = ""
		if m.managerID == m.local.ID {
			m.managerID = ""
			m.hasQuorum = false
		}
	}
	granted := false
	if req.Term == m.term && (m.votedFor == "" || m.votedFor == req.CandidateID) {
		m.votedFor = req.CandidateID
		m.lastLeaderPing = time.Now()
		granted = true
		_ = m.saveMetaLocked()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(voteResp{Term: m.term, VoteGranted: granted})
}

type heartbeatReq struct {
	Term             int64             `json:"term"`
	ManagerID        string            `json:"manager_id"`
	ClusterName      string            `json:"cluster_name"`
	ClusterUUID      string            `json:"cluster_uuid"`
	Nodes            []NodeInfo        `json:"nodes"`
	CommittedConfig  []string          `json:"committed_config"`
	AcceptedConfig   []string          `json:"accepted_config"`
	VotingExclusions []VotingExclusion `json:"voting_exclusions"`
	LeaderOpSeq      int64             `json:"leader_op_seq"`
}

type heartbeatResp struct {
	OK   bool     `json:"ok"`
	Term int64    `json:"term"`
	Node NodeInfo `json:"node"`
}

func (m *Manager) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req heartbeatReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	if m.detached || req.ClusterName != m.cfg.ClusterName || req.Term < m.term {
		term := m.term
		local := m.local
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(heartbeatResp{OK: false, Term: term, Node: local})
		return
	}
	changed := req.Term != m.term || req.ClusterUUID != m.clusterUUID ||
		!slices.Equal(m.committedConfig, req.CommittedConfig)
	if req.Term > m.term {
		m.term = req.Term
		m.votedFor = ""
	}
	m.managerID = req.ManagerID
	m.clusterUUID = req.ClusterUUID
	m.hasQuorum = true
	m.lastLeaderPing = time.Now()
	now := time.Now()
	nextPeers := map[string]NodeInfo{m.local.ID: m.local}
	nextSeen := map[string]time.Time{m.local.ID: now}
	var leaderAddr string
	for _, n := range req.Nodes {
		nextPeers[n.ID] = n
		nextSeen[n.ID] = now
		if n.ID == req.ManagerID {
			leaderAddr = n.TransportAddr
		}
	}
	var leftIDs, joinedIDs []string
	for id := range m.peers {
		if _, ok := nextPeers[id]; !ok {
			leftIDs = append(leftIDs, id)
		}
	}
	for id := range nextPeers {
		if _, ok := m.peers[id]; !ok {
			joinedIDs = append(joinedIDs, id)
		}
	}
	m.peers = nextPeers
	m.peerSeen = nextSeen
	m.committedConfig = append([]string{}, req.CommittedConfig...)
	m.acceptedConfig = append([]string{}, req.AcceptedConfig...)
	m.votingExclusions = append([]VotingExclusion{}, req.VotingExclusions...)
	if changed {
		_ = m.saveMetaLocked()
	}
	needSync := req.LeaderOpSeq > m.opSeq && !m.syncingOpLog && leaderAddr != ""
	if needSync {
		m.syncingOpLog = true
	}
	onLeft := m.onNodeLeft
	onJoined := m.onNodeJoined
	resp := heartbeatResp{OK: true, Term: m.term, Node: m.local}
	m.mu.Unlock()

	if onLeft != nil {
		for _, id := range leftIDs {
			onLeft(id)
		}
	}
	if onJoined != nil {
		for _, id := range joinedIDs {
			onJoined(id)
		}
	}
	if needSync {
		go m.catchUpOpLog(leaderAddr)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *Manager) doRPC(method, addr, path string, body any, out any) bool {
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return false
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, reader)
	if err != nil {
		return false
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.cfg.TransportToken != "" {
		req.Header.Set("X-Slop-Transport-Token", m.cfg.TransportToken)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out) == nil
	}
	return true
}

func (m *Manager) loop(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	m.discoverPeers()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.step()
		}
	}
}

func (m *Manager) discoverPeers() {
	m.mu.Lock()
	detached := m.detached
	decomAttr, decomVal := m.decomAttr, m.decomValue
	m.mu.Unlock()
	if detached {
		return
	}
	for _, addr := range m.cfg.SeedHosts {
		if addr == m.cfg.TransportAddr {
			continue
		}
		var resp helloResp
		if !m.doRPC(http.MethodGet, addr, "/_transport/hello", nil, &resp) {
			continue
		}
		if resp.Node.ClusterName != m.cfg.ClusterName || resp.Node.ID == "" {
			continue
		}
		if decomAttr != "" && resp.Node.Attrs[decomAttr] == decomVal {
			continue
		}
		m.mu.Lock()
		_, existed := m.peers[resp.Node.ID]
		m.peers[resp.Node.ID] = resp.Node
		m.peerSeen[resp.Node.ID] = time.Now()
		onJoined := m.onNodeJoined
		m.mu.Unlock()
		if !existed && onJoined != nil {
			onJoined(resp.Node.ID)
		}
	}
}

func (m *Manager) quorumNeededLocked() int {
	n := len(m.committedConfig)
	if n == 0 {
		if len(m.cfg.InitialManagerNodes) > 0 {
			n = len(m.cfg.InitialManagerNodes)
		} else {
			for _, p := range m.peers {
				if p.HasRole("cluster_manager") {
					n++
				}
			}
		}
	}
	if n < 1 {
		return 1
	}
	return n/2 + 1
}

func (m *Manager) isLocalExcludedLocked() bool {
	for _, e := range m.votingExclusions {
		if e.NodeID == m.local.ID {
			return true
		}
	}
	return false
}

// AddVotingExclusions adds the named/ID'd cluster_manager nodes (or absent
// placeholders) to the voting config exclusions list, recomputes the voting
// configuration, and forces a leadership step-down if the current manager was
// excluded.
func (m *Manager) AddVotingExclusions(names, ids []string) {
	m.mu.Lock()
	existing := map[string]bool{}
	for _, e := range m.votingExclusions {
		existing[e.NodeID+"|"+e.NodeName] = true
	}
	addExcl := func(e VotingExclusion) {
		k := e.NodeID + "|" + e.NodeName
		if !existing[k] {
			existing[k] = true
			m.votingExclusions = append(m.votingExclusions, e)
		}
	}
	for _, name := range names {
		var found *NodeInfo
		for _, p := range m.peers {
			if p.Name == name {
				cp := p
				found = &cp
				break
			}
		}
		if found != nil {
			if !found.HasRole("cluster_manager") {
				continue // data-only node is a no-op
			}
			addExcl(VotingExclusion{NodeID: found.ID, NodeName: found.Name})
		} else {
			addExcl(VotingExclusion{NodeID: "_absent_", NodeName: name})
		}
	}
	for _, id := range ids {
		var found *NodeInfo
		for _, p := range m.peers {
			if p.ID == id {
				cp := p
				found = &cp
				break
			}
		}
		if found != nil {
			if !found.HasRole("cluster_manager") {
				continue
			}
			addExcl(VotingExclusion{NodeID: found.ID, NodeName: found.Name})
		} else {
			addExcl(VotingExclusion{NodeID: id, NodeName: "_absent_"})
		}
	}
	m.recomputeVotingConfigLocked()
	// Check if current manager is now excluded.
	mgrExcluded := false
	for _, e := range m.votingExclusions {
		if e.NodeID != "" && e.NodeID == m.managerID {
			mgrExcluded = true
			break
		}
	}
	if mgrExcluded {
		m.term++
		if len(m.committedConfig) > 0 {
			m.managerID = m.committedConfig[0]
			m.hasQuorum = true
			m.lastLeaderPing = time.Now()
		} else {
			m.managerID = ""
		}
	}
	_ = m.saveMetaLocked()
	m.mu.Unlock()
}

// ClearVotingExclusions clears voting exclusions. If waitForRemoval is true
// and any excluded node is still live in the cluster, returns false (timeout).
func (m *Manager) ClearVotingExclusions(waitForRemoval bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if waitForRemoval {
		for _, e := range m.votingExclusions {
			if e.NodeID != "" && e.NodeID != "_absent_" {
				if _, alive := m.peers[e.NodeID]; alive {
					return false
				}
			}
		}
	}
	m.votingExclusions = nil
	m.recomputeVotingConfigLocked()
	_ = m.saveMetaLocked()
	return true
}

// SetDecommissionedZone marks a zone as decommissioned. Nodes in that zone
// detach from the cluster; nodes in remaining zones remove them from peers
// and voting config.
func (m *Manager) SetDecommissionedZone(attr, val string) {
	m.mu.Lock()
	m.decomAttr = attr
	m.decomValue = val
	if m.local.Attrs[attr] == val {
		m.detached = true
		m.managerID = ""
		m.hasQuorum = false
		m.peers = map[string]NodeInfo{m.local.ID: m.local}
		m.peerSeen = map[string]time.Time{m.local.ID: time.Now()}
		m.mu.Unlock()
		return
	}
	var leftIDs []string
	for id, p := range m.peers {
		if id != m.local.ID && p.Attrs[attr] == val {
			delete(m.peers, id)
			delete(m.peerSeen, id)
			leftIDs = append(leftIDs, id)
		}
	}
	m.recomputeVotingConfigLocked()
	if m.managerID != "" {
		if _, ok := m.peers[m.managerID]; !ok {
			m.term++
			if len(m.committedConfig) > 0 {
				m.managerID = m.committedConfig[0]
				m.hasQuorum = true
				m.lastLeaderPing = time.Now()
			} else {
				m.managerID = ""
			}
		}
	}
	_ = m.saveMetaLocked()
	onLeft := m.onNodeLeft
	m.mu.Unlock()

	if onLeft != nil {
		for _, id := range leftIDs {
			onLeft(id)
		}
	}
}

// ClearDecommissionedZone lifts the active zone decommission.
func (m *Manager) ClearDecommissionedZone() {
	m.mu.Lock()
	m.decomAttr = ""
	m.decomValue = ""
	m.detached = false
	m.mu.Unlock()
}

func (m *Manager) step() {
	m.discoverPeers()

	m.mu.Lock()
	if m.detached {
		m.mu.Unlock()
		return
	}
	isManager := m.managerID == m.local.ID
	if !isManager && m.managerID != "" && time.Since(m.lastLeaderPing) > 1500*time.Millisecond {
		m.managerID = ""
		m.hasQuorum = false
	}
	isEligible := m.local.HasRole("cluster_manager") && !m.isLocalExcludedLocked()
	timedOut := time.Since(m.lastLeaderPing) > m.electionTimeout
	m.mu.Unlock()

	if isManager {
		m.sendHeartbeats()
		return
	}
	if isEligible && timedOut {
		m.runElection()
	}
}

func (m *Manager) runElection() {
	m.mu.Lock()
	m.managerID = ""
	m.hasQuorum = false
	m.term++
	term := m.term
	m.votedFor = m.local.ID
	m.lastLeaderPing = time.Now()
	m.electionTimeout = randomElectionTimeout()
	_ = m.saveMetaLocked()
	var targets []NodeInfo
	for _, p := range m.peers {
		if p.ID != m.local.ID && p.HasRole("cluster_manager") && p.TransportAddr != "" {
			targets = append(targets, p)
		}
	}
	req := voteReq{
		Term:          term,
		CandidateID:   m.local.ID,
		CandidateName: m.local.Name,
		ClusterName:   m.cfg.ClusterName,
	}
	needed := m.quorumNeededLocked()
	m.mu.Unlock()

	votes := 1 // self
	for _, p := range targets {
		var resp voteResp
		if m.doRPC(http.MethodPost, p.TransportAddr, "/_transport/vote", req, &resp) {
			if resp.Term > term {
				m.mu.Lock()
				if resp.Term > m.term {
					m.term = resp.Term
					m.votedFor = ""
					_ = m.saveMetaLocked()
				}
				m.mu.Unlock()
				return
			}
			if resp.VoteGranted {
				votes++
			}
		}
	}
	if votes < needed {
		return
	}
	m.mu.Lock()
	if m.term != term {
		m.mu.Unlock()
		return
	}
	m.managerID = m.local.ID
	m.hasQuorum = true
	if m.clusterUUID == "_na_" || m.clusterUUID == "" {
		m.clusterUUID = randomNodeID()
	}
	m.recomputeVotingConfigLocked()
	_ = m.saveMetaLocked()
	m.mu.Unlock()
	m.sendHeartbeats()
}

func (m *Manager) recomputeVotingConfigLocked() {
	excluded := map[string]bool{}
	for _, e := range m.votingExclusions {
		excluded[e.NodeID] = true
	}
	var eligible []string
	for _, p := range m.peers {
		if p.HasRole("cluster_manager") && !excluded[p.ID] {
			eligible = append(eligible, p.ID)
		}
	}
	sort.Strings(eligible)
	if len(eligible) > 0 {
		m.committedConfig = eligible
		m.acceptedConfig = eligible
	}
}

func (m *Manager) sendHeartbeats() {
	m.mu.Lock()
	if m.managerID != m.local.ID {
		m.mu.Unlock()
		return
	}
	now := time.Now()
	var leftIDs []string
	for id, seen := range m.peerSeen {
		if id != m.local.ID && now.Sub(seen) > 1500*time.Millisecond {
			delete(m.peers, id)
			delete(m.peerSeen, id)
			leftIDs = append(leftIDs, id)
		}
	}
	m.recomputeVotingConfigLocked()
	_ = m.saveMetaLocked()
	nodes := make([]NodeInfo, 0, len(m.peers))
	for _, p := range m.peers {
		nodes = append(nodes, p)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	req := heartbeatReq{
		Term:             m.term,
		ManagerID:        m.managerID,
		ClusterName:      m.cfg.ClusterName,
		ClusterUUID:      m.clusterUUID,
		Nodes:            nodes,
		CommittedConfig:  append([]string{}, m.committedConfig...),
		AcceptedConfig:   append([]string{}, m.acceptedConfig...),
		VotingExclusions: append([]VotingExclusion{}, m.votingExclusions...),
		LeaderOpSeq:      m.opSeq,
	}
	needed := m.quorumNeededLocked()
	var targets []NodeInfo
	for _, p := range m.peers {
		if p.ID != m.local.ID && p.TransportAddr != "" {
			targets = append(targets, p)
		}
	}
	onLeft := m.onNodeLeft
	m.mu.Unlock()

	if onLeft != nil {
		for _, id := range leftIDs {
			onLeft(id)
		}
	}

	ackedEligible := 1 // self
	for _, p := range targets {
		var resp heartbeatResp
		if m.doRPC(http.MethodPost, p.TransportAddr, "/_transport/heartbeat", req, &resp) {
			if resp.Term > req.Term {
				m.mu.Lock()
				if resp.Term > m.term {
					m.term = resp.Term
					m.votedFor = ""
					m.managerID = ""
					m.hasQuorum = false
					_ = m.saveMetaLocked()
				}
				m.mu.Unlock()
				return
			}
			if resp.OK {
				m.mu.Lock()
				m.peers[resp.Node.ID] = resp.Node
				m.peerSeen[resp.Node.ID] = time.Now()
				m.mu.Unlock()
				if p.HasRole("cluster_manager") {
					ackedEligible++
				}
			}
		}
	}
	m.mu.Lock()
	if m.managerID == m.local.ID {
		if ackedEligible < needed {
			m.hasQuorum = false
			m.managerID = ""
		} else {
			m.hasQuorum = true
			m.lastLeaderPing = time.Now()
		}
	}
	m.mu.Unlock()
}

// IsMutatingRequest reports whether an HTTP request mutates cluster or index state.
func IsMutatingRequest(method, path string) bool {
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
		return false
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	op := parts[0]
	if !strings.HasPrefix(op, "_") && len(parts) >= 2 {
		op = parts[1]
	}
	switch op {
	case "_search", "_msearch", "_count", "_mget", "_analyze", "_validate", "_explain",
		"_field_caps", "_search_shards", "_render", "_termvectors", "_mtermvectors", "_rank_eval":
		return false
	}
	if strings.HasPrefix(path, "/_cluster/allocation/explain") ||
		strings.HasPrefix(path, "/_plugins/_security/authinfo") ||
		strings.HasPrefix(path, "/_search/scroll") ||
		strings.HasPrefix(path, "/_search/point_in_time") {
		return false
	}
	return true
}

type forwardedReq struct {
	Seq         int64  `json:"seq,omitempty"`
	Forwarded   bool   `json:"forwarded,omitempty"`
	Method      string `json:"method"`
	RequestURI  string `json:"request_uri"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

type forwardedResp struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

func (m *Manager) execLocal(f forwardedReq) forwardedResp {
	req := httptest.NewRequest(f.Method, f.RequestURI, bytes.NewReader(f.Body))
	if f.ContentType != "" {
		req.Header.Set("Content-Type", f.ContentType)
	}
	req.Header.Set("X-Slop-Internal", "1")
	if f.Forwarded {
		req.Header.Set("X-Slop-Forwarded", "1")
	}
	rec := httptest.NewRecorder()
	m.localHandler.ServeHTTP(rec, req)
	return forwardedResp{
		Status:      rec.Code,
		ContentType: rec.Header().Get("Content-Type"),
		Body:        rec.Body.Bytes(),
	}
}

func (m *Manager) handleOpLog(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	m.mu.Lock()
	var out []replicatedOp
	for _, op := range m.opLog {
		if op.Seq > since {
			out = append(out, op)
		}
	}
	m.mu.Unlock()
	if out == nil {
		out = []replicatedOp{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (m *Manager) catchUpOpLog(leaderAddr string) {
	defer func() {
		m.mu.Lock()
		m.syncingOpLog = false
		m.mu.Unlock()
	}()
	m.mu.Lock()
	since := m.opSeq
	m.mu.Unlock()

	var ops []replicatedOp
	if !m.doRPC(http.MethodGet, leaderAddr, fmt.Sprintf("/_transport/oplog?since=%d", since), nil, &ops) {
		return
	}
	for _, op := range ops {
		m.mu.Lock()
		already := op.Seq <= m.opSeq
		m.mu.Unlock()
		if already {
			continue
		}
		m.execLocal(op.Req)
		m.mu.Lock()
		if op.Seq > m.opSeq {
			m.opSeq = op.Seq
			m.opLog = append(m.opLog, op)
			_ = m.saveMetaLocked()
		}
		m.mu.Unlock()
	}
}

func (m *Manager) handleApply(w http.ResponseWriter, r *http.Request) {
	var f forwardedReq
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp := m.execLocal(f)
	if f.Seq > 0 {
		m.mu.Lock()
		if f.Seq > m.opSeq {
			m.opSeq = f.Seq
			m.opLog = append(m.opLog, replicatedOp{Seq: f.Seq, Req: f})
			_ = m.saveMetaLocked()
		}
		m.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *Manager) handleForward(w http.ResponseWriter, r *http.Request) {
	var f forwardedReq
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp := m.coordinateAsManager(f)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *Manager) coordinateAsManager(f forwardedReq) forwardedResp {
	snap := m.Snapshot()
	if snap.ManagerID == "" || !snap.HasQuorum {
		return forwardedResp{
			Status:      503,
			ContentType: "application/json; charset=UTF-8",
			Body:        []byte(`{"error":{"root_cause":[{"type":"cluster_manager_not_discovered_exception","reason":null}],"type":"cluster_manager_not_discovered_exception","reason":null},"status":503}`),
		}
	}
	if snap.ManagerID != snap.Local.ID {
		if mgr, ok := snap.NodeByID(snap.ManagerID); ok && mgr.TransportAddr != "" {
			f.Forwarded = true
			var out forwardedResp
			if m.doRPC(http.MethodPost, mgr.TransportAddr, "/_transport/forward", f, &out) {
				return out
			}
		}
		return forwardedResp{
			Status:      503,
			ContentType: "application/json; charset=UTF-8",
			Body:        []byte(`{"error":{"root_cause":[{"type":"cluster_manager_not_discovered_exception","reason":null}],"type":"cluster_manager_not_discovered_exception","reason":null},"status":503}`),
		}
	}
	resp := m.execLocal(f)
	if resp.Status < 400 {
		m.mu.Lock()
		m.opSeq++
		f.Seq = m.opSeq
		m.opLog = append(m.opLog, replicatedOp{Seq: f.Seq, Req: f})
		_ = m.saveMetaLocked()
		m.mu.Unlock()

		var wg sync.WaitGroup
		for _, p := range snap.Nodes {
			if p.ID == snap.Local.ID || p.TransportAddr == "" {
				continue
			}
			wg.Add(1)
			go func(addr string) {
				defer wg.Done()
				var ack forwardedResp
				m.doRPC(http.MethodPost, addr, "/_transport/apply", f, &ack)
			}(p.TransportAddr)
		}
		wg.Wait()
	}
	return resp
}

// Coordinate routes mutating HTTP requests through the elected cluster manager
// and replicates acknowledged changes to all live peers. Returns true if the
// request was handled.
func (m *Manager) Coordinate(w http.ResponseWriter, r *http.Request) bool {
	if m == nil || m.cfg.TransportAddr == "" || m.localHandler == nil {
		return false
	}
	if r.Header.Get("X-Slop-Internal") == "1" {
		return false
	}
	if !IsMutatingRequest(r.Method, r.URL.Path) {
		return false
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return false
	}
	resp := m.coordinateAsManager(forwardedReq{
		Method:      r.Method,
		RequestURI:  r.URL.RequestURI(),
		ContentType: r.Header.Get("Content-Type"),
		Body:        body,
	})
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
	return true
}
