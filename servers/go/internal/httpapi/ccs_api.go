package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/wildcard"
)

type remoteClusterConfig struct {
	Alias           string
	Mode            string // "sniff" or "proxy"
	Seeds           []string
	ProxyAddress    string
	SkipUnavailable bool
}

func (s *Server) remoteClustersLocked() map[string]*remoteClusterConfig {
	// Merge persistent then transient (transient overrides persistent).
	merged := map[string]any{}
	for k, v := range s.ClusterPersistent {
		if strings.HasPrefix(k, "cluster.remote.") {
			merged[k] = v
		}
	}
	for k, v := range s.ClusterTransient {
		if strings.HasPrefix(k, "cluster.remote.") {
			merged[k] = v
		}
	}
	byAlias := map[string]*remoteClusterConfig{}
	for k, v := range merged {
		rest := strings.TrimPrefix(k, "cluster.remote.")
		alias, field, ok := strings.Cut(rest, ".")
		if !ok || alias == "" || field == "" {
			continue
		}
		cfg := byAlias[alias]
		if cfg == nil {
			cfg = &remoteClusterConfig{Alias: alias, Mode: "sniff"}
			byAlias[alias] = cfg
		}
		switch field {
		case "mode":
			cfg.Mode = strings.ToLower(strings.TrimSpace(settingsString(v)))
		case "proxy_address":
			cfg.ProxyAddress = strings.TrimSpace(settingsString(v))
		case "skip_unavailable":
			cfg.SkipUnavailable = strings.EqualFold(strings.TrimSpace(settingsString(v)), "true")
		case "seeds":
			cfg.Seeds = parseStringSliceSetting(v)
		}
	}
	// Only return enabled remotes (those with seeds or proxy_address).
	out := map[string]*remoteClusterConfig{}
	for alias, cfg := range byAlias {
		if cfg.Mode == "proxy" && cfg.ProxyAddress != "" {
			out[alias] = cfg
		} else if cfg.Mode != "proxy" && len(cfg.Seeds) > 0 {
			cfg.Mode = "sniff"
			out[alias] = cfg
		}
	}
	return out
}

func parseStringSliceSetting(v any) []string {
	switch t := v.(type) {
	case []any:
		var out []string
		for _, item := range t {
			if s := strings.TrimSpace(settingsString(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string{}, t...)
	case string:
		var out []string
		for _, p := range strings.Split(t, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

// validateRemoteClusterSettings validates cluster.remote.<alias>.* settings
// before applying them to persistent/transient cluster settings.
func (s *Server) validateRemoteClusterSettings(candidates map[string]any, targetStore map[string]any) *apierr.Error {
	// Build effective view of remote settings after applying candidates.
	effective := map[string]any{}
	for k, v := range s.ClusterPersistent {
		if strings.HasPrefix(k, "cluster.remote.") {
			effective[k] = v
		}
	}
	for k, v := range s.ClusterTransient {
		if strings.HasPrefix(k, "cluster.remote.") {
			effective[k] = v
		}
	}
	_ = targetStore
	touchedAliases := map[string]bool{}
	for k, v := range candidates {
		if !strings.HasPrefix(k, "cluster.remote.") {
			continue
		}
		if v == nil {
			deleteWildcardClusterSettings(effective, k)
			continue
		}
		rest := strings.TrimPrefix(k, "cluster.remote.")
		alias, field, ok := strings.Cut(rest, ".")
		if !ok || alias == "" || field == "" {
			continue
		}
		touchedAliases[alias] = true
		effective[k] = v
		switch field {
		case "mode":
			mode := strings.ToLower(strings.TrimSpace(settingsString(v)))
			if mode != "sniff" && mode != "proxy" {
				return &apierr.Error{
					Type:   "illegal_argument_exception",
					Status: 400,
					Reason: "No enum constant org.opensearch.transport.RemoteConnectionStrategy.ConnectionStrategy." + strings.ToUpper(mode),
				}
			}
		case "seeds":
			seeds := parseStringSliceSetting(v)
			for _, seed := range seeds {
				host, portStr, err := net.SplitHostPort(seed)
				if err != nil || host == "" || portStr == "" {
					return &apierr.Error{
						Type:   "illegal_argument_exception",
						Status: 400,
						Reason: fmt.Sprintf("remote hosts need to be configured as [host:port], found [%s] instead", seed),
					}
				}
				if p, err := strconv.Atoi(portStr); err != nil || p < 1 || p > 65535 {
					return &apierr.Error{
						Type:   "illegal_argument_exception",
						Status: 400,
						Reason: fmt.Sprintf("remote hosts need to be configured as [host:port], found [%s] instead", seed),
					}
				}
			}
		}
	}
	for alias := range touchedAliases {
		mode := "sniff"
		if mv, ok := effective["cluster.remote."+alias+".mode"]; ok && mv != nil {
			mode = strings.ToLower(strings.TrimSpace(settingsString(mv)))
		}
		seeds := parseStringSliceSetting(effective["cluster.remote."+alias+".seeds"])
		proxyAddr := ""
		if pv, ok := effective["cluster.remote."+alias+".proxy_address"]; ok && pv != nil {
			proxyAddr = strings.TrimSpace(settingsString(pv))
		}
		if mode == "proxy" && len(seeds) > 0 {
			return &apierr.Error{
				Type:   "illegal_argument_exception",
				Status: 400,
				Reason: fmt.Sprintf(`Setting "cluster.remote.%s.seeds" cannot be used with the configured "cluster.remote.%s.mode" [required=SNIFF, configured=PROXY]`, alias, alias),
			}
		}
		if _, hasSkip := candidates["cluster.remote."+alias+".skip_unavailable"]; hasSkip && candidates["cluster.remote."+alias+".skip_unavailable"] != nil {
			enabled := (mode == "proxy" && proxyAddr != "") || (mode != "proxy" && len(seeds) > 0)
			if !enabled {
				return &apierr.Error{
					Type:   "illegal_argument_exception",
					Status: 400,
					Reason: fmt.Sprintf("Cannot configure setting [cluster.remote.%s.skip_unavailable] if remote cluster is not enabled.", alias),
				}
			}
		}
	}
	return nil
}

func (s *Server) handleRemoteInfoCCS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	s.mu.RLock()
	remotes := s.remoteClustersLocked()
	s.mu.RUnlock()

	out := map[string]any{}
	for alias, cfg := range remotes {
		if cfg.Mode == "proxy" {
			_, _, ok := s.cluster.ProbeRemote(cfg.ProxyAddress)
			sockets := 0
			if ok {
				sockets = 18
			}
			out[alias] = map[string]any{
				"connected":                    ok,
				"mode":                         "proxy",
				"proxy_address":                cfg.ProxyAddress,
				"server_name":                  "",
				"num_proxy_sockets_connected":  sockets,
				"max_proxy_socket_connections": 18,
				"initial_connect_timeout":      "30s",
				"skip_unavailable":             cfg.SkipUnavailable,
			}
		} else {
			connected := false
			numNodes := 0
			for _, seed := range cfg.Seeds {
				if _, nc, ok := s.cluster.ProbeRemote(seed); ok {
					connected = true
					if nc > 3 {
						nc = 3
					}
					numNodes = nc
					break
				}
			}
			seedsAny := make([]any, 0, len(cfg.Seeds))
			for _, seed := range cfg.Seeds {
				seedsAny = append(seedsAny, seed)
			}
			out[alias] = map[string]any{
				"connected":                   connected,
				"mode":                        "sniff",
				"seeds":                       seedsAny,
				"num_nodes_connected":         numNodes,
				"max_connections_per_cluster": 3,
				"initial_connect_timeout":     "30s",
				"skip_unavailable":            cfg.SkipUnavailable,
			}
		}
	}
	writeJSON(w, 200, out)
}

type ccsRemoteTarget struct {
	Alias string
	Index string
	Cfg   *remoteClusterConfig
}

// splitCCSTargets splits an index expression into local specs and matched remote targets.
// Unknown cluster aliases (matching no configured remote) stay in localSpecs so they
// produce normal local index_not_found_exception errors.
func (s *Server) splitCCSTargets(indexSpec string) (localSpecs []string, remoteTargets []ccsRemoteTarget) {
	if !strings.Contains(indexSpec, ":") {
		return nil, nil
	}
	s.mu.RLock()
	remotes := s.remoteClustersLocked()
	s.mu.RUnlock()
	if len(remotes) == 0 {
		return nil, nil
	}
	aliases := make([]string, 0, len(remotes))
	for a := range remotes {
		aliases = append(aliases, a)
	}
	sort.Strings(aliases)

	for _, tok := range strings.Split(indexSpec, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if aliasPat, idxPat, hasColon := strings.Cut(tok, ":"); hasColon {
			matched := false
			for _, a := range aliases {
				if wildcard.Match(aliasPat, a) {
					remoteTargets = append(remoteTargets, ccsRemoteTarget{
						Alias: a, Index: idxPat, Cfg: remotes[a],
					})
					matched = true
				}
			}
			if !matched {
				localSpecs = append(localSpecs, tok)
			}
		} else {
			localSpecs = append(localSpecs, tok)
		}
	}
	return localSpecs, remoteTargets
}

func (s *Server) resolveRemoteHTTP(cfg *remoteClusterConfig) (httpAddr string, seedUsed string, ok bool) {
	if cfg.Mode == "proxy" {
		addr, _, ok := s.cluster.ProbeRemote(cfg.ProxyAddress)
		return addr, cfg.ProxyAddress, ok
	}
	firstSeed := ""
	for _, seed := range cfg.Seeds {
		if firstSeed == "" {
			firstSeed = seed
		}
		if addr, _, ok := s.cluster.ProbeRemote(seed); ok {
			return addr, seed, true
		}
	}
	return "", firstSeed, false
}

func connectTransportError(seed string) map[string]any {
	return map[string]any{
		"error": map[string]any{
			"root_cause": []any{map[string]any{
				"type":   "connect_transport_exception",
				"reason": fmt.Sprintf("[][%s] connect_exception", seed),
			}},
			"type":   "connect_transport_exception",
			"reason": fmt.Sprintf("[][%s] connect_exception", seed),
			"caused_by": map[string]any{
				"type":   "connect_exception",
				"reason": fmt.Sprintf("Connection refused (connect failed): /%s", seed),
			},
		},
		"status": 500,
	}
}

var ccsHTTPClient = &http.Client{Timeout: 10 * time.Second}

func ccsHTTPRequest(method, httpAddr, path, rawQuery string, body []byte) (int, map[string]any, error) {
	u := "http://" + httpAddr + path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ccsHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = jsonv.Unmarshal(raw, &out)
	return resp.StatusCode, out, nil
}

func (s *Server) execLocalHTTP(method, path, rawQuery string, body []byte) (int, map[string]any) {
	u := path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req := httptest.NewRequest(method, u, bytes.NewReader(body))
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Slop-Internal", "1")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = jsonv.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// handleCCSSearch handles /<indexSpec>/_search when indexSpec targets at least
// one configured remote cluster. Returns true if handled.
func (s *Server) handleCCSSearch(w http.ResponseWriter, r *http.Request, indexSpec string) bool {
	localSpecs, remoteTargets := s.splitCCSTargets(indexSpec)
	if len(remoteTargets) == 0 {
		return false
	}
	bodyRaw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(bytes.TrimSpace(bodyRaw)) > 0 {
		_ = jsonv.Unmarshal(bodyRaw, &body)
	}
	if body == nil {
		body = map[string]any{}
	}

	reqFrom := 0
	reqSize := 10
	if v, ok := body["from"]; ok {
		if f, ok := jsonv.ToFloat(v); ok {
			reqFrom = int(f)
		}
	} else if qf := r.URL.Query().Get("from"); qf != "" {
		if n, err := strconv.Atoi(qf); err == nil {
			reqFrom = n
		}
	}
	if v, ok := body["size"]; ok {
		if f, ok := jsonv.ToFloat(v); ok {
			reqSize = int(f)
		}
	} else if qs := r.URL.Query().Get("size"); qs != "" {
		if n, err := strconv.Atoi(qs); err == nil {
			reqSize = n
		}
	}

	// Build sub-request body with from=0, size=reqFrom+reqSize so global sort+slice works.
	subBody := map[string]any{}
	for k, v := range body {
		subBody[k] = v
	}
	subBody["from"] = 0
	if reqSize > 0 {
		subBody["size"] = reqFrom + reqSize
	} else {
		subBody["size"] = 0
	}
	subRaw, _ := json.Marshal(subBody)

	// Strip CCS-only query params before forwarding.
	qCopy := url.Values{}
	for k, vals := range r.URL.Query() {
		if k == "ccs_minimize_roundtrips" || k == "from" || k == "size" {
			continue
		}
		qCopy[k] = vals
	}
	subQuery := qCopy.Encode()

	minimizeRT := !strings.EqualFold(r.URL.Query().Get("ccs_minimize_roundtrips"), "false")
	ignoreUnavail := paramBool(r, "ignore_unavailable")

	type clusterRes struct {
		alias string
		resp  map[string]any
	}
	var results []clusterRes
	totalClusters := 0
	succClusters := 0
	skippedClusters := 0

	if len(localSpecs) > 0 {
		totalClusters++
		localPath := "/" + strings.Join(localSpecs, ",") + "/_search"
		code, out := s.execLocalHTTP(http.MethodPost, localPath, subQuery, subRaw)
		if code >= 400 {
			writeJSON(w, code, out)
			return true
		}
		succClusters++
		results = append(results, clusterRes{alias: "", resp: out})
	}

	// Group remote targets per alias (preserving order, allowing same alias multiple times if listed separately).
	for _, rt := range remoteTargets {
		totalClusters++
		httpAddr, seedUsed, ok := s.resolveRemoteHTTP(rt.Cfg)
		if !ok {
			if rt.Cfg.SkipUnavailable {
				skippedClusters++
				continue
			}
			writeJSON(w, 500, connectTransportError(seedUsed))
			return true
		}
		remotePath := "/" + rt.Index + "/_search"
		code, out, err := ccsHTTPRequest(http.MethodPost, httpAddr, remotePath, subQuery, subRaw)
		if err != nil {
			if rt.Cfg.SkipUnavailable {
				skippedClusters++
				continue
			}
			writeJSON(w, 500, connectTransportError(seedUsed))
			return true
		}
		if code == 404 && ignoreUnavail {
			succClusters++
			results = append(results, clusterRes{
				alias: rt.Alias,
				resp: map[string]any{
					"_shards": map[string]any{"total": 0, "successful": 0, "skipped": 0, "failed": 0},
					"hits":    map[string]any{"total": map[string]any{"value": 0, "relation": "eq"}, "hits": []any{}},
				},
			})
			continue
		}
		if code >= 400 {
			writeJSON(w, code, out)
			return true
		}
		succClusters++
		results = append(results, clusterRes{alias: rt.Alias, resp: out})
	}

	// Merge hits, shards, and aggregations.
	totalHits := int64(0)
	shTotal, shSucc, shSkip, shFail := 0, 0, 0, 0
	var allHits []map[string]any
	var aggInputs []struct {
		alias string
		aggs  map[string]any
	}
	for _, cr := range results {
		if sh, ok := cr.resp["_shards"].(map[string]any); ok {
			if f, ok := jsonv.ToFloat(sh["total"]); ok {
				shTotal += int(f)
			}
			if f, ok := jsonv.ToFloat(sh["successful"]); ok {
				shSucc += int(f)
			}
			if f, ok := jsonv.ToFloat(sh["skipped"]); ok {
				shSkip += int(f)
			}
			if f, ok := jsonv.ToFloat(sh["failed"]); ok {
				shFail += int(f)
			}
		}
		if hitsObj, ok := cr.resp["hits"].(map[string]any); ok {
			if totObj, ok := hitsObj["total"].(map[string]any); ok {
				if f, ok := jsonv.ToFloat(totObj["value"]); ok {
					totalHits += int64(f)
				}
			}
			if list, ok := hitsObj["hits"].([]any); ok {
				for _, item := range list {
					if hm, ok := item.(map[string]any); ok {
						if cr.alias != "" {
							if idxName, _ := hm["_index"].(string); idxName != "" {
								hm["_index"] = cr.alias + ":" + idxName
							}
						}
						allHits = append(allHits, hm)
					}
				}
			}
		}
		if ag, ok := cr.resp["aggregations"].(map[string]any); ok && len(ag) > 0 {
			aggInputs = append(aggInputs, struct {
				alias string
				aggs  map[string]any
			}{alias: cr.alias, aggs: ag})
		}
	}

	// Sort merged hits.
	sortDirs := extractCCSSortDirs(body["sort"])
	sort.SliceStable(allHits, func(i, j int) bool {
		if len(sortDirs) > 0 {
			si, _ := allHits[i]["sort"].([]any)
			sj, _ := allHits[j]["sort"].([]any)
			for k := 0; k < len(sortDirs) && k < len(si) && k < len(sj); k++ {
				cmp := compareCCSSortVal(si[k], sj[k])
				if cmp != 0 {
					if sortDirs[k] { // desc
						return cmp > 0
					}
					return cmp < 0
				}
			}
		}
		fi, _ := jsonv.ToFloat(allHits[i]["_score"])
		fj, _ := jsonv.ToFloat(allHits[j]["_score"])
		if fi != fj {
			return fi > fj
		}
		ii, _ := allHits[i]["_index"].(string)
		ij, _ := allHits[j]["_index"].(string)
		if ii != ij {
			return ii < ij
		}
		idi, _ := allHits[i]["_id"].(string)
		idj, _ := allHits[j]["_id"].(string)
		return idi < idj
	})

	// Apply from/size slice.
	var pageHits []any
	if reqSize > 0 && reqFrom < len(allHits) {
		end := reqFrom + reqSize
		if end > len(allHits) {
			end = len(allHits)
		}
		pageHits = make([]any, 0, end-reqFrom)
		for _, h := range allHits[reqFrom:end] {
			pageHits = append(pageHits, h)
		}
	} else {
		pageHits = []any{}
	}

	var maxScore any
	for _, h := range allHits {
		if f, ok := jsonv.ToFloat(h["_score"]); ok {
			if maxScore == nil || f > maxScore.(float64) {
				maxScore = f
			}
		}
	}

	resp := map[string]any{
		"took":      1,
		"timed_out": false,
		"_shards": map[string]any{
			"total": shTotal, "successful": shSucc, "skipped": shSkip, "failed": shFail,
		},
		"_clusters": map[string]any{
			"total": totalClusters, "successful": succClusters, "skipped": skippedClusters,
		},
		"hits": map[string]any{
			"total":     map[string]any{"value": totalHits, "relation": "eq"},
			"max_score": maxScore,
			"hits":      pageHits,
		},
	}
	if minimizeRT {
		resp["num_reduce_phases"] = 3
	}
	if len(aggInputs) > 0 {
		aggSpec, _ := body["aggs"].(map[string]any)
		if aggSpec == nil {
			aggSpec, _ = body["aggregations"].(map[string]any)
		}
		resp["aggregations"] = mergeCCSAggs(aggSpec, aggInputs)
	}
	writeJSON(w, 200, resp)
	return true
}

func extractCCSSortDirs(raw any) []bool {
	// true = desc, false = asc
	list, ok := raw.([]any)
	if !ok {
		if raw != nil {
			list = []any{raw}
		}
	}
	var dirs []bool
	for _, item := range list {
		switch t := item.(type) {
		case string:
			dirs = append(dirs, t == "_score")
		case map[string]any:
			for _, v := range t {
				switch o := v.(type) {
				case string:
					dirs = append(dirs, strings.EqualFold(o, "desc"))
				case map[string]any:
					ord, _ := o["order"].(string)
					dirs = append(dirs, strings.EqualFold(ord, "desc"))
				default:
					dirs = append(dirs, false)
				}
				break
			}
		}
	}
	return dirs
}

func compareCCSSortVal(a, b any) int {
	fa, oka := jsonv.ToFloat(a)
	fb, okb := jsonv.ToFloat(b)
	if oka && okb {
		if fa < fb {
			return -1
		}
		if fa > fb {
			return 1
		}
		return 0
	}
	sa := fmt.Sprintf("%v", a)
	sb := fmt.Sprintf("%v", b)
	return strings.Compare(sa, sb)
}

func mergeCCSAggs(aggSpec map[string]any, inputs []struct {
	alias string
	aggs  map[string]any
}) map[string]any {
	out := map[string]any{}
	names := map[string]bool{}
	for _, inp := range inputs {
		for k := range inp.aggs {
			names[k] = true
		}
	}
	for name := range names {
		// Detect agg type from spec or first value.
		isIndexTerms := false
		aggType := ""
		if specMap, ok := aggSpec[name].(map[string]any); ok {
			for t, cfg := range specMap {
				aggType = t
				if t == "terms" {
					if cm, ok := cfg.(map[string]any); ok {
						if f, _ := cm["field"].(string); f == "_index" {
							isIndexTerms = true
						}
					}
				}
				break
			}
		}
		switch aggType {
		case "sum":
			sum := 0.0
			for _, inp := range inputs {
				if m, ok := inp.aggs[name].(map[string]any); ok {
					if f, ok := jsonv.ToFloat(m["value"]); ok {
						sum += f
					}
				}
			}
			out[name] = map[string]any{"value": sum}
		case "max":
			var best *float64
			for _, inp := range inputs {
				if m, ok := inp.aggs[name].(map[string]any); ok {
					if f, ok := jsonv.ToFloat(m["value"]); ok {
						if best == nil || f > *best {
							v := f
							best = &v
						}
					}
				}
			}
			if best == nil {
				out[name] = map[string]any{"value": nil}
			} else {
				out[name] = map[string]any{"value": *best}
			}
		case "min":
			var best *float64
			for _, inp := range inputs {
				if m, ok := inp.aggs[name].(map[string]any); ok {
					if f, ok := jsonv.ToFloat(m["value"]); ok {
						if best == nil || f < *best {
							v := f
							best = &v
						}
					}
				}
			}
			if best == nil {
				out[name] = map[string]any{"value": nil}
			} else {
				out[name] = map[string]any{"value": *best}
			}
		case "terms":
			counts := map[string]int64{}
			for _, inp := range inputs {
				if m, ok := inp.aggs[name].(map[string]any); ok {
					if blist, ok := m["buckets"].([]any); ok {
						for _, b := range blist {
							if bm, ok := b.(map[string]any); ok {
								key := fmt.Sprintf("%v", bm["key"])
								if isIndexTerms && inp.alias != "" {
									key = inp.alias + ":" + key
								}
								dc, _ := jsonv.ToFloat(bm["doc_count"])
								counts[key] += int64(dc)
							}
						}
					}
				}
			}
			type kv struct {
				k string
				c int64
			}
			var arr []kv
			for k, c := range counts {
				arr = append(arr, kv{k, c})
			}
			sort.Slice(arr, func(i, j int) bool {
				if arr[i].c != arr[j].c {
					return arr[i].c > arr[j].c
				}
				return arr[i].k < arr[j].k
			})
			buckets := make([]any, 0, len(arr))
			for _, e := range arr {
				buckets = append(buckets, map[string]any{"key": e.k, "doc_count": e.c})
			}
			out[name] = map[string]any{
				"doc_count_error_upper_bound": 0,
				"sum_other_doc_count":         0,
				"buckets":                     buckets,
			}
		default:
			for _, inp := range inputs {
				if v, ok := inp.aggs[name]; ok {
					out[name] = v
					break
				}
			}
		}
	}
	return out
}

// handleCCSCount handles /<indexSpec>/_count when indexSpec has remote targets.
func (s *Server) handleCCSCount(w http.ResponseWriter, r *http.Request, indexSpec string) bool {
	localSpecs, remoteTargets := s.splitCCSTargets(indexSpec)
	if len(remoteTargets) == 0 {
		return false
	}
	bodyRaw, _ := io.ReadAll(r.Body)
	rawQ := r.URL.RawQuery
	totalCount := int64(0)
	shTotal, shSucc, shSkip, shFail := 0, 0, 0, 0

	if len(localSpecs) > 0 {
		code, out := s.execLocalHTTP(r.Method, "/"+strings.Join(localSpecs, ",")+"/_count", rawQ, bodyRaw)
		if code >= 400 {
			writeJSON(w, code, out)
			return true
		}
		if f, ok := jsonv.ToFloat(out["count"]); ok {
			totalCount += int64(f)
		}
		if sh, ok := out["_shards"].(map[string]any); ok {
			if f, ok := jsonv.ToFloat(sh["total"]); ok {
				shTotal += int(f)
			}
			if f, ok := jsonv.ToFloat(sh["successful"]); ok {
				shSucc += int(f)
			}
		}
	}
	for _, rt := range remoteTargets {
		httpAddr, seedUsed, ok := s.resolveRemoteHTTP(rt.Cfg)
		if !ok {
			if rt.Cfg.SkipUnavailable {
				continue
			}
			writeJSON(w, 500, connectTransportError(seedUsed))
			return true
		}
		code, out, err := ccsHTTPRequest(r.Method, httpAddr, "/"+rt.Index+"/_count", rawQ, bodyRaw)
		if err != nil {
			if rt.Cfg.SkipUnavailable {
				continue
			}
			writeJSON(w, 500, connectTransportError(seedUsed))
			return true
		}
		if code >= 400 {
			writeJSON(w, code, out)
			return true
		}
		if f, ok := jsonv.ToFloat(out["count"]); ok {
			totalCount += int64(f)
		}
		if sh, ok := out["_shards"].(map[string]any); ok {
			if f, ok := jsonv.ToFloat(sh["total"]); ok {
				shTotal += int(f)
			}
			if f, ok := jsonv.ToFloat(sh["successful"]); ok {
				shSucc += int(f)
			}
		}
	}
	writeJSON(w, 200, map[string]any{
		"count": totalCount,
		"_shards": map[string]any{
			"total": shTotal, "successful": shSucc, "skipped": shSkip, "failed": shFail,
		},
	})
	return true
}

// handleCCSFieldCaps handles /<indexSpec>/_field_caps when indexSpec has remote targets.
func (s *Server) handleCCSFieldCaps(w http.ResponseWriter, r *http.Request, indexSpec string) bool {
	localSpecs, remoteTargets := s.splitCCSTargets(indexSpec)
	if len(remoteTargets) == 0 {
		return false
	}
	rawQ := r.URL.RawQuery
	indicesSet := map[string]bool{}
	fieldsOut := map[string]any{}

	mergeFC := func(alias string, out map[string]any) {
		if idxList, ok := out["indices"].([]any); ok {
			for _, x := range idxList {
				if name, _ := x.(string); name != "" {
					if alias != "" {
						name = alias + ":" + name
					}
					indicesSet[name] = true
				}
			}
		}
		if fm, ok := out["fields"].(map[string]any); ok {
			for fname, ftypes := range fm {
				existing, _ := fieldsOut[fname].(map[string]any)
				if existing == nil {
					existing = map[string]any{}
					fieldsOut[fname] = existing
				}
				if ftm, ok := ftypes.(map[string]any); ok {
					for tname, tval := range ftm {
						existing[tname] = tval
					}
				}
			}
		}
	}

	if len(localSpecs) > 0 {
		code, out := s.execLocalHTTP(http.MethodGet, "/"+strings.Join(localSpecs, ",")+"/_field_caps", rawQ, nil)
		if code == 200 {
			mergeFC("", out)
		}
	}
	for _, rt := range remoteTargets {
		httpAddr, _, ok := s.resolveRemoteHTTP(rt.Cfg)
		if !ok {
			continue // field_caps ignores unreachable remotes
		}
		code, out, err := ccsHTTPRequest(http.MethodGet, httpAddr, "/"+rt.Index+"/_field_caps", rawQ, nil)
		if err == nil && code == 200 {
			mergeFC(rt.Alias, out)
		}
	}
	idxList := make([]any, 0, len(indicesSet))
	names := make([]string, 0, len(indicesSet))
	for n := range indicesSet {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		idxList = append(idxList, n)
	}
	writeJSON(w, 200, map[string]any{
		"indices": idxList,
		"fields":  fieldsOut,
	})
	return true
}

// handleCCSResolveIndex handles /_resolve/index/<spec> when spec has remote targets.
func (s *Server) handleCCSResolveIndex(w http.ResponseWriter, r *http.Request, spec string) bool {
	localSpecs, remoteTargets := s.splitCCSTargets(spec)
	if len(remoteTargets) == 0 {
		return false
	}
	rawQ := r.URL.RawQuery
	indicesOut := []any{}
	aliasesOut := []any{}
	dsOut := []any{}

	mergeResolve := func(alias string, out map[string]any) {
		if list, ok := out["indices"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					if alias != "" {
						if name, _ := m["name"].(string); name != "" {
							m["name"] = alias + ":" + name
						}
					}
					indicesOut = append(indicesOut, m)
				}
			}
		}
		if list, ok := out["aliases"].([]any); ok {
			aliasesOut = append(aliasesOut, list...)
		}
		if list, ok := out["data_streams"].([]any); ok {
			dsOut = append(dsOut, list...)
		}
	}

	if len(localSpecs) > 0 {
		code, out := s.execLocalHTTP(http.MethodGet, "/_resolve/index/"+strings.Join(localSpecs, ","), rawQ, nil)
		if code == 200 {
			mergeResolve("", out)
		}
	}
	for _, rt := range remoteTargets {
		httpAddr, _, ok := s.resolveRemoteHTTP(rt.Cfg)
		if !ok {
			continue // resolve/index ignores unreachable remotes
		}
		code, out, err := ccsHTTPRequest(http.MethodGet, httpAddr, "/_resolve/index/"+rt.Index, rawQ, nil)
		if err == nil && code == 200 {
			mergeResolve(rt.Alias, out)
		}
	}
	writeJSON(w, 200, map[string]any{
		"indices":      indicesOut,
		"aliases":      aliasesOut,
		"data_streams": dsOut,
	})
	return true
}
