package httpapi

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/wildcard"
)

func formatWeightFloat(f float64) string {
	if f == 0 {
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func (s *Server) clusterAwarenessAttrs() []string {
	raw := s.clusterSettingStr("cluster.routing.allocation.awareness.attributes")
	if raw == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) isAwarenessAttr(attr string) bool {
	for _, a := range s.clusterAwarenessAttrs() {
		if a == attr {
			return true
		}
	}
	return false
}

func (s *Server) isWeightedRoutingIgnored() bool {
	return strings.EqualFold(strings.TrimSpace(s.clusterSettingStr("cluster.routing.ignore_weighted_routing")), "true")
}

func (s *Server) isWeightedRoutingStrict() bool {
	v := strings.TrimSpace(s.clusterSettingStr("cluster.routing.weighted.strict"))
	if v == "" {
		return true
	}
	return !strings.EqualFold(v, "false")
}

// activeZeroWeightZones returns the awareness attribute and the set of zones
// currently weighed to 0.0 (empty if weights are not active or ignored).
func (s *Server) activeZeroWeightZones() (string, map[string]bool) {
	if s.isWeightedRoutingIgnored() || s.weightedAttr == "" || len(s.weightedWeights) == 0 {
		return "", nil
	}
	zeros := map[string]bool{}
	for z, w := range s.weightedWeights {
		if w == 0.0 {
			zeros[z] = true
		}
	}
	if len(zeros) == 0 {
		return "", nil
	}
	return s.weightedAttr, zeros
}

func (s *Server) isLocalNodeWeighedAway() bool {
	attr, zeros := s.activeZeroWeightZones()
	if attr == "" || len(zeros) == 0 {
		return false
	}
	snap := s.clusterSnapshot()
	return zeros[snap.Local.Attrs[attr]]
}

func (s *Server) handleWeightedRouting(w http.ResponseWriter, r *http.Request, segs []string) {
	// Expected paths under /_cluster/routing:
	//   /_cluster/routing/awareness/weights            -> segs = ["awareness", "weights"]
	//   /_cluster/routing/awareness/<attr>/weights     -> segs = ["awareness", "<attr>", "weights"]
	if len(segs) == 2 && segs[0] == "awareness" && segs[1] == "weights" {
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", "DELETE")
			writeJSON(w, 405, map[string]any{
				"error":  fmt.Sprintf("Incorrect HTTP method for uri [/_cluster/routing/awareness/weights] and method [%s], allowed: [DELETE]", r.Method),
				"status": 405,
			})
			return
		}
		s.handleWeightedRoutingDelete(w, r, "")
		return
	}
	if len(segs) == 3 && segs[0] == "awareness" && segs[2] == "weights" {
		attr := segs[1]
		switch r.Method {
		case http.MethodGet:
			s.handleWeightedRoutingGet(w, r, attr)
		case http.MethodPut:
			s.handleWeightedRoutingPut(w, r, attr)
		case http.MethodDelete:
			s.handleWeightedRoutingDelete(w, r, attr)
		default:
			methodNotAllowed(w, r, "GET,PUT,DELETE")
		}
		return
	}
	writeNoHandler(w, r)
}

func (s *Server) invalidAwarenessAttrErr(r *http.Request, attr string, isMutating bool) *apierr.Error {
	errType := "action_request_validation_exception"
	if isMutating && r.Header.Get("X-Slop-Forwarded") == "1" {
		errType = "illegal_argument_exception"
	}
	return &apierr.Error{
		Type:   errType,
		Status: 400,
		Reason: fmt.Sprintf("Validation Failed: 1: invalid awareness attribute %s requested for weighted routing;", attr),
	}
}

func (s *Server) handleWeightedRoutingGet(w http.ResponseWriter, r *http.Request, attr string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.isAwarenessAttr(attr) {
		writeError(w, s.invalidAwarenessAttrErr(r, attr, false))
		return
	}
	snap := s.clusterSnapshot()
	weightsOut := map[string]any{}
	if s.weightedAttr == attr {
		for k, v := range s.weightedWeights {
			weightsOut[k] = formatWeightFloat(v)
		}
	}
	resp := map[string]any{
		"weights":                    weightsOut,
		"discovered_cluster_manager": snap.ManagerID != "",
	}
	if s.weightedInit {
		resp["_version"] = s.weightedVersion
	}
	writeJSON(w, 200, resp)
}

func (s *Server) handleWeightedRoutingPut(w http.ResponseWriter, r *http.Request, attr string) {
	body, apiErr := readJSON(r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isAwarenessAttr(attr) {
		writeError(w, s.invalidAwarenessAttrErr(r, attr, true))
		return
	}

	rawVer, hasVer := body["_version"]
	var reqVer int64
	if hasVer && rawVer != nil {
		switch v := rawVer.(type) {
		case float64:
			if v != math.Trunc(v) {
				writeError(w, &apierr.Error{Type: "parse_exception", Status: 400,
					Reason: fmt.Sprintf("failed to parse weighted routing request [%s], unknown type", attr)})
				return
			}
			reqVer = int64(v)
		default:
			if f, ok := jsonv.ToFloat(v); ok {
				// Reject string values like "x" or "0".
				if _, isStr := v.(string); isStr {
					writeError(w, &apierr.Error{Type: "parse_exception", Status: 400,
						Reason: fmt.Sprintf("failed to parse weighted routing request [%s], unknown type", attr)})
					return
				}
				reqVer = int64(f)
			} else {
				writeError(w, &apierr.Error{Type: "parse_exception", Status: 400,
					Reason: fmt.Sprintf("failed to parse weighted routing request [%s], unknown type", attr)})
				return
			}
		}
	}

	rawWeights, hasWeights := body["weights"]
	if !hasWeights || rawWeights == nil {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: Weights are missing;"})
		return
	}
	weightsMap, ok := rawWeights.(map[string]any)
	if !ok || len(weightsMap) == 0 {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: Weights are missing;"})
		return
	}

	parsed := make(map[string]float64, len(weightsMap))
	var zeroKeys []string
	for k, rawVal := range weightsMap {
		strVal, isStr := rawVal.(string)
		if !isStr {
			writeError(w, &apierr.Error{Type: "parse_exception", Status: 400,
				Reason: "failed to parse weighted routing request attribute [null], unknown type"})
			return
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(strVal), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			writeError(w, &apierr.Error{Type: "number_format_exception", Status: 400,
				Reason: fmt.Sprintf("For input string: %q", strVal)})
			return
		}
		parsed[k] = f
		if f == 0.0 {
			zeroKeys = append(zeroKeys, k)
		}
	}

	if !hasVer || rawVer == nil {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: Version is missing;"})
		return
	}

	if len(zeroKeys) > 1 {
		sort.Strings(zeroKeys)
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: fmt.Sprintf("Validation Failed: 1: There are too many attribute values [%s] given zero weight [%d]. Maximum expected number of routing weights having zero weight is [1];",
				strings.Join(zeroKeys, ", "), len(zeroKeys))})
		return
	}

	expectedVer := int64(-1)
	if s.weightedInit {
		expectedVer = s.weightedVersion
	}
	if reqVer != expectedVer {
		writeError(w, &apierr.Error{
			Type:   "unsupported_weighted_routing_state_exception",
			Status: 409,
			Reason: fmt.Sprintf("requested version is %d but cluster weighted routing metadata is at a different version %d ", reqVer, expectedVer),
		})
		return
	}

	// Every zone with live data nodes or in forced awareness values must have a weight.
	snap := s.clusterSnapshot()
	requiredZones := map[string]bool{}
	for _, n := range snap.DataNodes() {
		if z := n.Attrs[attr]; z != "" {
			requiredZones[z] = true
		}
	}
	_, forced, _ := s.clusterAwarenessConfig()
	for _, z := range forced {
		if z != "" {
			requiredZones[z] = true
		}
	}
	reqList := make([]string, 0, len(requiredZones))
	for z := range requiredZones {
		reqList = append(reqList, z)
	}
	sort.Strings(reqList)
	for _, z := range reqList {
		if _, ok := parsed[z]; !ok {
			writeError(w, &apierr.Error{
				Type:   "unsupported_weighted_routing_state_exception",
				Status: 409,
				Reason: fmt.Sprintf("weight for [%s] is not set and it is part of forced awareness value or a routing node has this attribute.", z),
			})
			return
		}
	}

	if s.decomAttr == attr && s.decomValue != "" {
		if wv, ok := parsed[s.decomValue]; !ok || wv != 0.0 {
			writeError(w, &apierr.Error{
				Type:   "unsupported_weighted_routing_state_exception",
				Status: 409,
				Reason: fmt.Sprintf("weight for [%s] must be set to [0.0] as it is under decommission action", s.decomValue),
			})
			return
		}
	}

	s.weightedInit = true
	s.weightedVersion = expectedVer + 1
	s.weightedAttr = attr
	s.weightedWeights = parsed
	s.bumpState()
	writeJSON(w, 200, map[string]any{"acknowledged": true})
}

func (s *Server) handleWeightedRoutingDelete(w http.ResponseWriter, r *http.Request, attr string) {
	body, apiErr := readJSON(r)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if attr != "" && !s.isAwarenessAttr(attr) {
		writeError(w, s.invalidAwarenessAttrErr(r, attr, true))
		return
	}
	if len(s.weightedWeights) == 0 || (attr != "" && s.weightedAttr != attr) {
		effAttr := attr
		if effAttr == "" {
			effAttr = s.weightedAttr
		}
		writeError(w, &apierr.Error{
			Type:   "resource_not_found_exception",
			Status: 404,
			Reason: fmt.Sprintf("weighted routing metadata does not have weights set for awareness attribute %s", effAttr),
		})
		return
	}
	reqVer := int64(-2)
	if rawVer, ok := body["_version"]; ok && rawVer != nil {
		if f, ok := jsonv.ToFloat(rawVer); ok {
			reqVer = int64(f)
		}
	}
	if reqVer != s.weightedVersion {
		writeError(w, &apierr.Error{
			Type:   "unsupported_weighted_routing_state_exception",
			Status: 409,
			Reason: fmt.Sprintf("requested version is %d but cluster weighted routing metadata is at a different version %d ", reqVer, s.weightedVersion),
		})
		return
	}
	s.weightedWeights = nil
	s.weightedVersion++
	s.bumpState()
	writeJSON(w, 200, map[string]any{"acknowledged": true})
}

// deleteWildcardClusterSettings removes any keys matching pattern (e.g. "cluster.routing.weighted.*")
// when a cluster setting update sets a wildcard key to null.
func deleteWildcardClusterSettings(store map[string]any, pattern string) {
	if !strings.ContainsAny(pattern, "*?") {
		delete(store, pattern)
		return
	}
	for k := range store {
		if wildcard.Match(pattern, k) {
			delete(store, k)
		}
	}
}
