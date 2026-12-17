package httpapi

import (
	"fmt"
	"net/http"
	"strings"

	"slopensearch/internal/apierr"
)

func (s *Server) handleDecommission(w http.ResponseWriter, r *http.Request, segs []string) {
	// Routes under /_cluster/decommission:
	//   DELETE /_cluster/decommission/awareness
	//   GET    /_cluster/decommission/awareness/<attr>/_status
	//   PUT    /_cluster/decommission/awareness/<attr>/<value>
	if len(segs) == 1 && segs[0] == "awareness" {
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, r, "DELETE")
			return
		}
		s.mu.Lock()
		s.decomAttr = ""
		s.decomValue = ""
		s.decomStatus = ""
		s.decomReqID = ""
		s.cluster.ClearDecommissionedZone()
		s.bumpState()
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"acknowledged": true})
		return
	}
	if len(segs) == 3 && segs[0] == "awareness" && segs[2] == "_status" {
		if r.Method != http.MethodGet {
			methodNotAllowed(w, r, "GET")
			return
		}
		attr := segs[1]
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.decomAttr == attr && s.decomValue != "" && s.decomStatus != "" {
			writeJSON(w, 200, map[string]any{s.decomValue: s.decomStatus})
			return
		}
		writeJSON(w, 200, map[string]any{})
		return
	}
	if len(segs) == 3 && segs[0] == "awareness" {
		if r.Method != http.MethodPut {
			methodNotAllowed(w, r, "PUT")
			return
		}
		attr := segs[1]
		val := segs[2]
		if val == "" || strings.HasSuffix(r.URL.Path, "/") {
			writeJSON(w, 400, map[string]any{
				"error": fmt.Sprintf("no handler found for uri [%s] and method [%s]", r.URL.Path, r.Method),
			})
			return
		}
		s.handleDecommissionPut(w, r, attr, val)
		return
	}
	writeJSON(w, 400, map[string]any{
		"error": fmt.Sprintf("no handler found for uri [%s] and method [%s]", r.URL.Path, r.Method),
	})
}

func (s *Server) handleDecommissionPut(w http.ResponseWriter, r *http.Request, attr, val string) {
	q := r.URL.Query()
	delayStr := q.Get("delay_timeout")
	noDelay := paramBool(r, "no_delay")
	if delayStr != "" {
		if _, ok := parseTimeout(delayStr); !ok {
			writeError(w, &apierr.Error{
				Type:   "illegal_argument_exception",
				Status: 400,
				Reason: fmt.Sprintf("failed to parse setting [delay_timeout] with value [%s] as a time value: unit is missing or unrecognized", delayStr),
			})
			return
		}
		if noDelay {
			writeError(w, &apierr.Error{
				Type:   "action_request_validation_exception",
				Status: 400,
				Reason: fmt.Sprintf("Validation Failed: 1: Invalid decommission request. no_delay is true and delay_timeout is set to [%s];", delayStr),
			})
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prefix := fmt.Sprintf("[DecommissionAttribute{attributeName='%s', attributeValue='%s'}] ", attr, val)
	if s.decomAttr != "" && s.decomValue != "" {
		if s.decomAttr == attr && s.decomValue == val {
			writeError(w, &apierr.Error{
				Type:   "decommissioning_failed_exception",
				Status: 400,
				Reason: prefix + fmt.Sprintf("same request is already in status [%s]", s.decomStatus),
			})
			return
		}
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + fmt.Sprintf(
				"one awareness attribute [DecommissionAttribute{attributeName='%s', attributeValue='%s'}] already successfully decommissioned, recommission before triggering another decommission",
				s.decomAttr, s.decomValue,
			),
		})
		return
	}

	if !s.isAwarenessAttr(attr) {
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + "invalid awareness attribute requested for decommissioning",
		})
		return
	}

	_, forced, _ := s.clusterAwarenessConfig()
	if len(forced) == 0 {
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + "forced awareness attribute [{}] doesn't have the decommissioning attribute",
		})
		return
	}

	if len(s.weightedWeights) == 0 || s.weightedAttr != attr {
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + fmt.Sprintf("no weights are specified to attribute [%s]", attr),
		})
		return
	}

	inForced := false
	for _, z := range forced {
		if z == val {
			inForced = true
			break
		}
	}
	if !inForced {
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + fmt.Sprintf("forced awareness attribute [%s] doesn't have the decommissioning attribute", strings.Join(forced, ",")),
		})
		return
	}

	wt, hasW := s.weightedWeights[val]
	if !hasW || wt != 0.0 {
		writeError(w, &apierr.Error{
			Type:   "decommissioning_failed_exception",
			Status: 400,
			Reason: prefix + fmt.Sprintf("weight for decommissioned attribute is expected to be [0.0] but found [%s]", formatWeightFloat(wt)),
		})
		return
	}

	s.decomAttr = attr
	s.decomValue = val
	s.decomStatus = "SUCCESSFUL"
	s.decomReqID = randomID20(s)
	s.bumpState()
	// Release s.mu before calling SetDecommissionedZone because it triggers onNodeLeft.
	s.mu.Unlock()
	s.cluster.SetDecommissionedZone(attr, val)
	s.mu.Lock()

	writeJSON(w, 200, map[string]any{"acknowledged": true})
}
