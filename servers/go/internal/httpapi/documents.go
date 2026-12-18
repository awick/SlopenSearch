package httpapi

import (
	"bytes"
	crand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
	"slopensearch/internal/search"
	"slopensearch/internal/settings"
)

// resolveOrCreateWriteTarget is resolveWriteTarget that auto-creates a missing
// index (with a valid name) for index, update and bulk requests.
func (s *Server) resolveOrCreateWriteTarget(name string) (*model.Index, *apierr.Error) {
	idx, err := s.resolveWriteTarget(name)
	if err == nil {
		return idx, nil
	}
	if err.Type != "index_not_found_exception" {
		return nil, err
	}
	if !s.autoCreateAllowed(name) {
		return nil, err
	}
	if verr := validateIndexName(name); verr != nil {
		return nil, verr
	}
	return s.createIndexInternal(name, map[string]any{}, false)
}

func unknownParams(r *http.Request, allowed map[string]bool) *apierr.Error {
	var bad []string
	for k := range r.URL.Query() {
		if !allowed[k] {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return &apierr.Error{Type: "illegal_argument_exception", Status: 400,
		Reason: unrecognizedParamsReason(r.URL.Path, bad, allowed)}
}

func refreshValue(r *http.Request) (string, *apierr.Error) {
	if _, ok := r.URL.Query()["refresh"]; !ok {
		return "", nil
	}
	v := r.URL.Query().Get("refresh")
	switch v {
	case "":
		return "true", nil
	case "true", "false", "wait_for":
		return v, nil
	default:
		return "", &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "Unknown value for refresh: [" + v + "]."}
	}
}

func readDocBody(r *http.Request) (map[string]any, []byte, *apierr.Error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, apierr.BadRequest("failed to read body")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, raw, &apierr.Error{Type: "parse_exception", Status: 400, Reason: "request body is required"}
	}
	if e := xcontentDocError(r, trimmed); e != nil {
		return nil, raw, e
	}
	if trimmed[0] != '{' {
		return nil, raw, &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
			Reason:   "Failed to parse request body",
			CausedBy: &apierr.Error{Type: "not_x_content_exception", Reason: "Compressor detection can only be called on some xcontent bytes or compressed xcontent bytes"}}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		ct := "x_content_parse_exception"
		if strings.Contains(err.Error(), "unexpected EOF") || strings.Contains(err.Error(), "unexpected end") {
			ct = "unexpected_end_of_input_exception"
		}
		return nil, raw, &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
			Reason:   "Failed to parse request body",
			CausedBy: &apierr.Error{Type: ct, Reason: err.Error()}}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, raw, &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
			Reason:   "Failed to parse request body",
			CausedBy: &apierr.Error{Type: "illegal_argument_exception", Reason: "trailing data"}}
	}
	if e := invalidUTF8Error(raw); e != nil {
		return nil, raw, e
	}
	return out, raw, nil
}

func routingMissing(idx *model.Index, id string) *apierr.Error {
	return &apierr.Error{Type: "routing_missing_exception", Status: 400,
		Reason: "routing is required for [" + idx.Name + "]/[" + id + "]"}
}

func requestRouting(r *http.Request) string {
	return r.URL.Query().Get("routing")
}

func parseVersionParams(r *http.Request) (int64, string, bool, *apierr.Error) {
	q := r.URL.Query()
	vt := q.Get("version_type")
	if _, ok := q["version"]; !ok {
		return 0, vt, false, nil
	}
	v, err := strconv.ParseInt(q.Get("version"), 10, 64)
	if err != nil {
		return 0, vt, true, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: illegal version value [" + q.Get("version") + "];"}
	}
	if vt == "" {
		vt = "internal"
	}
	return v, vt, true, nil
}

func versionConflict(idx *model.Index, id, reason string) *apierr.Error {
	return &apierr.Error{Type: "version_conflict_engine_exception", Status: 409, Reason: reason,
		Fields: map[string]any{"index": idx.Name, "shard": "0"}}
}

func plannedVersion(idx *model.Index, id string, r *http.Request) (int64, *apierr.Error) {
	old := idx.CurrentVersion(id)
	_, exists := idx.Docs[id]
	v, vt, has, err := parseVersionParams(r)
	if err != nil {
		return 0, err
	}
	if !has {
		if vt == "external" || vt == "external_gte" {
			return 0, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: illegal version value [null];"}
		}
		if vt != "" && vt != "internal" {
			return 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "No version type match [" + vt + "]"}
		}
		return old + 1, nil
	}
	switch vt {
	case "internal":
		return 0, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: internal versioning can not be used for optimistic concurrency control. Please use `if_seq_no` and `if_primary_term` instead;"}
	case "external":
		if v < 0 {
			return 0, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: illegal version value [" + strconv.FormatInt(v, 10) + "];"}
		}
		if exists && old >= v {
			return 0, versionConflict(idx, id, fmt.Sprintf("[%s]: version conflict, current version [%d] is higher or equal to the one provided [%d]", id, old, v))
		}
		return v, nil
	case "external_gte":
		if exists && old > v {
			return 0, versionConflict(idx, id, fmt.Sprintf("[%s]: version conflict, current version [%d] is higher than the one provided [%d]", id, old, v))
		}
		return v, nil
	default:
		return 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "No version type match [" + vt + "]"}
	}
}

func checkIfSeq(r *http.Request, idx *model.Index, id string) *apierr.Error {
	q := r.URL.Query()
	seqRaw, hasSeq := q["if_seq_no"]
	termRaw, hasTerm := q["if_primary_term"]
	if !hasSeq && !hasTerm {
		return nil
	}
	if hasSeq && !hasTerm {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: ifSeqNo is set, but primary term is [0];"}
	}
	if !hasSeq && hasTerm {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: ifPrimaryTerm is set, but seq no is [-2];"}
	}
	seq, _ := strconv.ParseInt(seqRaw[0], 10, 64)
	term, _ := strconv.ParseInt(termRaw[0], 10, 64)
	curSeq, ok := idx.SeqNos[id]
	if !ok {
		curSeq = -2
	}
	curTerm := idx.PrimaryTerms[id]
	if curTerm == 0 {
		curTerm = 1
	}
	if !ok || curSeq != seq || curTerm != term {
		return versionConflict(idx, id, fmt.Sprintf("[%s]: version conflict, required seqNo [%d], primary term [%d]. current document has seqNo [%d] and primary term [%d]", id, seq, term, curSeq, curTerm))
	}
	return nil
}

func waitForActiveShards(r *http.Request, idx *model.Index) *apierr.Error {
	v := r.URL.Query().Get("wait_for_active_shards")
	if v == "" || v == "1" || v == "all" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err == nil && n > idx.NumShards() {
		return &apierr.Error{Type: "unavailable_shards_exception", Status: 503,
			Reason: fmt.Sprintf("Timeout waiting for [%d] shards to become active, only [%d] are active", n, idx.NumShards())}
	}
	return nil
}

var indexDocParams = map[string]bool{
	"op_type": true, "version": true, "version_type": true, "if_seq_no": true,
	"if_primary_term": true, "routing": true, "refresh": true, "timeout": true,
	"wait_for_active_shards": true, "pipeline": true, "require_alias": true,
	"error_trace": true, "human": true, "pretty": true, "filter_path": true,
	"source": true, "source_content_type": true,
}

var getDocParams = map[string]bool{
	"realtime": true, "version": true, "version_type": true, "routing": true,
	"preference": true, "_source": true, "_source_includes": true, "_source_excludes": true,
	"stored_fields": true, "refresh": true, "error_trace": true, "human": true,
	"pretty": true, "filter_path": true, "format": true,
}

var deleteDocParams = map[string]bool{
	"version": true, "version_type": true, "if_seq_no": true, "if_primary_term": true,
	"routing": true, "refresh": true, "timeout": true, "wait_for_active_shards": true,
	"error_trace": true, "human": true, "pretty": true, "filter_path": true,
}

var updateDocParams = map[string]bool{
	"if_seq_no": true, "if_primary_term": true, "routing": true, "refresh": true,
	"retry_on_conflict": true, "timeout": true, "wait_for_active_shards": true,
	"version": true, "version_type": true, "_source": true, "_source_includes": true,
	"_source_excludes": true, "error_trace": true, "human": true, "pretty": true,
	"filter_path": true,
}

func storedFieldSet(idx *model.Index) map[string]bool {
	out := map[string]bool{}
	props, _ := idx.Mappings["properties"].(map[string]any)
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for name, raw := range m {
			d, _ := raw.(map[string]any)
			if d == nil {
				continue
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			if b, _ := d["store"].(bool); b {
				out[path] = true
			}
			if sub, ok := d["properties"].(map[string]any); ok {
				walk(path, sub)
			}
		}
	}
	walk("", props)
	return out
}

func storedSpec(raw string, idx *model.Index) []string {
	if raw == "" {
		return nil
	}
	if raw == "*" {
		var all []string
		for p := range storedFieldSet(idx) {
			all = append(all, p)
		}
		sort.Strings(all)
		return all
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func storedFieldsFor(idx *model.Index, doc map[string]any, spec []string) map[string]any {
	if len(spec) == 0 {
		return nil
	}
	stored := storedFieldSet(idx)
	out := map[string]any{}
	for _, p := range spec {
		if p == "*" {
			for f := range stored {
				addStoredField(out, doc, f)
			}
			continue
		}
		if !stored[p] {
			continue
		}
		addStoredField(out, doc, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func addStoredField(out map[string]any, doc map[string]any, path string) {
	v, ok := mapping.FieldValue(doc, path)
	if !ok {
		return
	}
	vals := []any{}
	switch t := v.(type) {
	case []any:
		vals = append(vals, t...)
	default:
		vals = append(vals, t)
	}
	out[path] = vals
}

func sourceSpecFromValue(v any) ([]string, []string, bool) {
	switch t := v.(type) {
	case bool:
		if !t {
			return nil, nil, true
		}
		return nil, nil, false
	case string:
		if t == "false" {
			return nil, nil, true
		}
		if t == "true" || t == "" {
			return nil, nil, false
		}
		return search.SplitSourceList(t), nil, false
	case []any:
		var inc []string
		for _, e := range t {
			if s, ok := e.(string); ok {
				inc = append(inc, s)
			}
		}
		return inc, nil, false
	case map[string]any:
		var inc, exc []string
		if raw, ok := t["includes"]; ok {
			inc, _, _ = sourceSpecFromValue(raw)
		}
		if raw, ok := t["excludes"]; ok {
			exc, _, _ = sourceSpecFromValue(raw)
		}
		return inc, exc, false
	}
	return nil, nil, false
}

func checkMixedArray(idx *model.Index, v any, path string) *apierr.Error {
	if enabled, ok := idx.Mappings["enabled"].(bool); ok && !enabled {
		return nil
	}
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if def, ok := mapping.FieldDef(idx, p); ok {
				if b, ok := def["enabled"].(bool); ok && !b {
					continue
				}
			}
			if err := checkMixedArray(idx, e, p); err != nil {
				return err
			}
		}
	case []any:
		hasObj, hasScalar := false, false
		for _, e := range t {
			switch e.(type) {
			case map[string]any:
				hasObj = true
			case nil:
			default:
				hasScalar = true
			}
			if err := checkMixedArray(idx, e, path); err != nil {
				return err
			}
		}
		if hasObj && hasScalar {
			return &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "can't merge a non object mapping [" + path + "] with an object mapping"}
		}
	}
	return nil
}

func parseOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			out := ojson.Object{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := kt.(string)
				v, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, ojson.KV{key, v})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return out, nil
		case '[':
			out := []any{}
			for dec.More() {
				v, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return out, nil
		}
	case json.Number:
		if strings.ContainsAny(t.String(), ".eE") {
			f, _ := t.Float64()
			return jsonv.Float(f), nil
		}
		return t, nil
	case string, bool, nil:
		return t, nil
	}
	return nil, nil
}

func filterRawSource(raw []byte, includes, excludes []string) ([]byte, bool) {
	for _, p := range append(append([]string{}, includes...), excludes...) {
		if strings.Contains(p, ".") || strings.ContainsAny(p, "*?") {
			return nil, false
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := parseOrderedValue(dec)
	if err != nil {
		return nil, false
	}
	obj, ok := v.(ojson.Object)
	if !ok {
		return nil, false
	}
	var out ojson.Object
	if len(includes) == 0 {
		out = obj
	} else {
		want := map[string]bool{}
		for _, p := range includes {
			want[p] = true
		}
		for _, kv := range obj {
			if want[kv.K] {
				out = append(out, kv)
			}
		}
	}
	if len(excludes) > 0 {
		drop := map[string]bool{}
		for _, p := range excludes {
			drop[p] = true
		}
		kept := out[:0]
		for _, kv := range out {
			if !drop[kv.K] {
				kept = append(kept, kv)
			}
		}
		out = kept
	}
	b, err := out.MarshalJSON()
	if err != nil {
		return nil, false
	}
	return b, true
}

func (s *Server) handleIndexDoc(w http.ResponseWriter, r *http.Request, name, id, opType string) {
	access := scopedIndexAccess(r)
	defer s.lockScopedWrite(name, access)()
	if err := s.authorizeWriteTarget(access, name, documentIndexAction, false); err != nil {
		writeError(w, err)
		return
	}
	if err := unknownParams(r, indexDocParams); err != nil {
		writeError(w, err)
		return
	}
	rv, rerr := refreshValue(r)
	if rerr != nil {
		writeError(w, rerr)
		return
	}
	if op := r.URL.Query().Get("op_type"); op != "" {
		opType = op
	}
	if opType != "create" && opType != "index" {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: fmt.Sprintf("opType must be 'create' or 'index', found: [%s]", opType)})
		return
	}
	if id == "" && r.Method == http.MethodPut {
		methodNotAllowed(w, r, "POST")
		return
	}
	if len(id) > 512 {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: fmt.Sprintf("Validation Failed: 1: id is too long, must be no longer than 512 bytes but was: %d;", len(id))})
		return
	}
	idx, apiErr := s.resolveOrCreateWriteTarget(name)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if idx.Closed {
		writeError(w, errIndexClosed(idx))
		return
	}
	if apiErr := writeBlockError(idx); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if idx.DataStream != "" && opType != "create" && id != "" {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "only write ops with an op_type of create are allowed in data streams"})
		return
	}
	routing := requestRouting(r)
	if routing == "" {
		routing = aliasRoutingFor(idx, name)
	}
	autoID := id == ""
	if id == "" {
		id = randomID20(s)
	}
	writeShard := idx.ShardFor(id, routing)
	if apiErr := s.checkWriteWaitForActiveShards(r, idx, writeShard); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if idx.RoutingRequired() && routing == "" {
		if autoID {
			writeError(w, &apierr.Error{Type: "null_pointer_exception", Status: 500, Reason: "id must not be null"})
			return
		}
		writeError(w, routingMissing(idx, id))
		return
	}
	if p := r.URL.Query().Get("pipeline"); p != "" && p != "_none" {
		if _, ok := s.IngestPipelines[p]; !ok {
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "pipeline with id [" + p + "] does not exist"})
			return
		}
	}
	body, rawBody, berr := readDocBody(r)
	if berr != nil {
		if e := nonStdDocError(idx, id, r.URL.Query().Get("pipeline"), rawBody); e != nil {
			berr = e
		}
		writeError(w, berr)
		return
	}
	if idx.DataStream != "" {
		if derr := s.validateDataStreamDoc(idx, s.resolveDataStream(idx.DataStream), body); derr != nil {
			writeError(w, derr)
			return
		}
	}
	idx.EnsureDocState()
	if derr := checkMixedArray(idx, body, ""); derr != nil {
		writeError(w, derr)
		return
	}
	if err := checkIfSeq(r, idx, id); err != nil {
		writeError(w, err)
		return
	}
	_, existing := idx.Docs[id]
	if opType == "create" && existing {
		cur := idx.Versions[id]
		if cur == 0 {
			cur = 1
		}
		writeError(w, versionConflict(idx, id, fmt.Sprintf("[%s]: version conflict, document already exists (current version [%d])", id, cur)))
		return
	}
	ver, verr := plannedVersion(idx, id, r)
	if verr != nil {
		writeError(w, verr)
		return
	}
	params := map[string]any{}
	if p := r.URL.Query().Get("pipeline"); p != "" {
		params["pipeline"] = p
	}
	body, apiErr = s.ingest.Apply(idx, body, params)
	if apiErr != nil {
		if apiErr.Type == "drop_processor_exception" {
			writeJSON(w, 200, map[string]any{"_index": idx.Name, "_id": id, "_version": -3,
				"result": "noop", "_shards": map[string]any{"total": 0, "successful": 0, "failed": 0}})
			return
		}
		writeError(w, apiErr)
		return
	}
	if v, ok := params["_index"].(string); ok && v != "" && v != idx.Name {
		if err := s.authorizeWriteTarget(access, v, documentIndexAction, false); err != nil {
			writeError(w, err)
			return
		}
		target, terr := s.resolveOrCreateWriteTarget(v)
		if terr != nil {
			writeError(w, terr)
			return
		}
		idx = target
		idx.EnsureDocState()
	}
	if v, ok := params["_id"].(string); ok && v != "" {
		id = v
	}
	if v, ok := params["_routing"].(string); ok {
		routing = v
	}
	if params["pipeline"] != nil {
		rawBody = nil
	} else {
		if _, ok := settings.Find(idx.Settings, "default_pipeline"); ok {
			rawBody = nil
		}
		if _, ok := settings.Find(idx.Settings, "final_pipeline"); ok {
			rawBody = nil
		}
	}
	if derr := validatePercolatorDocs(idx, body, rawBody); derr != nil {
		writeError(w, derr)
		return
	}
	if derr := validateJoinDoc(idx, body, routing); derr != nil {
		writeError(w, derr)
		return
	}
	props := mapping.EnsureProperties(idx.Mappings)
	if derr := mappingShapeConflict(props, body); derr != nil {
		writeError(w, derr)
		return
	}
	if derr := checkDynamicStrict(idx, props, body); derr != nil {
		writeError(w, derr)
		return
	}
	if derr := mergeMappingForIndex(idx, props, body); derr != nil {
		writeError(w, derr)
		return
	}
	if derr := checkTotalFields(idx); derr != nil {
		writeError(w, derr)
		return
	}
	if derr := mapping.ComputeDocValues(idx, id, body); derr != nil {
		writeError(w, derr)
		return
	}
	if !existing {
		idx.AppendOrder(id)
	}
	idx.SetDoc(id, body)
	s.markWalDoc(idx, id)
	if mapping.KnnDeriveSource(idx, body) {
		rawBody = nil
	}
	idx.RawDocs[id] = append([]byte(nil), rawBody...)
	idx.SetVersion(id, ver, true)
	seq := idx.AllocSeqNo()
	idx.SeqNos[id] = seq
	pt := idx.ShardPrimaryTerm(writeShard)
	idx.SetPrimaryTerm(id, pt)
	idx.IndexTotal++
	if routing != "" {
		idx.Routing[id] = routing
	} else {
		delete(idx.Routing, id)
	}
	if rv == "true" || rv == "wait_for" {
		idx.Refresh()
	} else {
		idx.MarkPending(id, body, existing)
	}
	status := 201
	result := "created"
	if existing {
		status = 200
		result = "updated"
	}
	resp := ojson.Object{
		{"_index", idx.Name}, {"_id", id}, {"_version", ver}, {"result", result},
	}
	if rv == "true" {
		resp = append(resp, ojson.KV{"forced_refresh", true})
	}
	resp = append(resp, ojson.KV{"_shards", s.docWriteShardsAlloc(idx, writeShard)},
		ojson.KV{"_seq_no", seq}, ojson.KV{"_primary_term", pt})
	if routing != "" {
		resp = append(resp, ojson.KV{"_routing", routing})
	}
	if status == 201 {
		loc := "/" + idx.Name + "/_doc/" + javaURLEncode(id)
		if routing != "" {
			loc += "?routing=" + javaURLEncode(routing)
		}
		w.Header().Set("Location", loc)
	}
	writeJSON(w, status, resp)
}

func randUint64() uint64 {
	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		return 0
	}
	return binary.LittleEndian.Uint64(b[:])
}

func randomID20(s *Server) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	b := make([]byte, 20)
	for i := range b {
		b[i] = alphabet[int(randUint64()%uint64(len(alphabet)))]
	}
	return string(b)
}

func (s *Server) handleGetDoc(w http.ResponseWriter, r *http.Request, name, id string) {
	defer s.lockGetViewForTarget(name, r)()
	if err := unknownParams(r, getDocParams); err != nil {
		writeError(w, err)
		return
	}
	if err := strictBoolParam(r, "realtime"); err != nil {
		writeError(w, err)
		return
	}
	idx, apiErr := s.resolveSingleReadTarget(name)
	if apiErr != nil {
		if apiErr.Type == "index_not_found_exception" {
			apiErr.Fields = map[string]any{"index": name, "resource.type": "index_expression", "resource.id": name, "index_uuid": "_na_"}
		}
		writeError(w, apiErr)
		return
	}
	if idx.Closed {
		writeError(w, errIndexClosed(idx))
		return
	}
	if apiErr := readBlockError(idx); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	routing := requestRouting(r)
	if idx.RoutingRequired() && routing == "" {
		writeError(w, routingMissing(idx, id))
		return
	}
	if snap := s.clusterSnapshot(); snap.MultiNode {
		sh := idx.ShardFor(id, routing)
		alloc := s.indexAllocation(idx)
		hasActive := false
		if sh >= 0 && sh < len(alloc.Shards) {
			for _, c := range alloc.Shards[sh] {
				if c.State == "STARTED" {
					hasActive = true
					break
				}
			}
		}
		if !hasActive {
			writeError(w, &apierr.Error{
				Type:   "no_shard_available_action_exception",
				Status: 503,
				Reason: fmt.Sprintf("No shard available for [get [%s][%s]: routing [%s]]", idx.Name, id, routing),
			})
			return
		}
	}
	doc, ok := idx.DocSource(id)
	if !ok || !idx.RoutingMatches(id, routing) {
		writeJSON(w, 404, map[string]any{"_index": idx.Name, "_id": id, "found": false})
		return
	}
	if r.URL.Query().Get("realtime") == "false" {
		if _, pending := idx.Pending[id]; pending {
			writeJSON(w, 404, map[string]any{"_index": idx.Name, "_id": id, "found": false})
			return
		}
	}
	ver := idx.CurrentVersion(id)
	if vraw := r.URL.Query().Get("version"); vraw != "" {
		if want, err := strconv.ParseInt(vraw, 10, 64); err == nil && want != ver {
			writeError(w, versionConflict(idx, id, fmt.Sprintf("[%s]: version conflict, current version [%d] is different than the one provided [%d]", id, ver, want)))
			return
		}
	}
	seq := idx.SeqNos[id]
	term := idx.PrimaryTerms[id]
	if term == 0 {
		term = 1
	}
	sourceEnabled := idx.SourceEnabled()
	includes, excludes, omit, _ := sourceFilterFromQuery(r.URL.Query())
	if !sourceEnabled {
		omit = true
	}
	if len(includes) == 0 && len(excludes) == 0 {
		mInc, mExc, _ := mappingSourceSpec(idx)
		includes, excludes = mInc, mExc
	}
	storedSpecRaw := r.URL.Query().Get("stored_fields")
	if storedSpecRaw != "" {
		_, _, _, explicitSource := sourceFilterFromQuery(r.URL.Query())
		if !explicitSource {
			omit = true
		}
	}
	resp := ojson.Object{
		{"_index", idx.Name}, {"_id", id}, {"_version", ver}, {"_seq_no", seq},
		{"_primary_term", term},
	}
	if ign := idx.DocIgnored[id]; len(ign) > 0 {
		vals := make([]any, 0, len(ign))
		for _, f := range ign {
			vals = append(vals, f)
		}
		resp = append(resp, ojson.KV{"_ignored", vals})
	}
	resp = append(resp, ojson.KV{"found", true})
	if !omit {
		if len(includes) == 0 && len(excludes) == 0 {
			if raw, ok := idx.RawDocs[id]; ok && len(raw) > 0 {
				resp = append(resp, ojson.KV{"_source", ojson.Verbatim(raw)})
			} else {
				resp = append(resp, ojson.KV{"_source", doc})
			}
		} else if raw, ok := idx.RawDocs[id]; ok {
			if filtered, ok2 := filterRawSource(raw, includes, excludes); ok2 {
				resp = append(resp, ojson.KV{"_source", ojson.Verbatim(filtered)})
			} else {
				resp = append(resp, ojson.KV{"_source", jsonv.NormalizeNumbers(search.FilterSource(doc, includes, excludes))})
			}
		} else {
			resp = append(resp, ojson.KV{"_source", jsonv.NormalizeNumbers(search.FilterSource(doc, includes, excludes))})
		}
	}
	if fields := storedFieldsFor(idx, doc, storedSpec(storedSpecRaw, idx)); fields != nil {
		resp = append(resp, ojson.KV{"fields", fields})
	}
	if rr, ok := idx.Routing[id]; ok && rr != "" {
		resp = append(resp, ojson.KV{"_routing", rr})
	}
	writeJSON(w, 200, resp)
}

func (s *Server) handleGetSource(w http.ResponseWriter, r *http.Request, name, id string) {
	defer s.lockGetViewForTarget(name, r)()
	if err := unknownParams(r, getDocParams); err != nil {
		writeError(w, err)
		return
	}
	idx, apiErr := s.resolveSingleReadTarget(name)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if idx.Closed {
		writeError(w, errIndexClosed(idx))
		return
	}
	if apiErr := readBlockError(idx); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	routing := requestRouting(r)
	if idx.RoutingRequired() && routing == "" {
		writeError(w, routingMissing(idx, id))
		return
	}
	if snap := s.clusterSnapshot(); snap.MultiNode {
		sh := idx.ShardFor(id, routing)
		alloc := s.indexAllocation(idx)
		hasActive := false
		if sh >= 0 && sh < len(alloc.Shards) {
			for _, c := range alloc.Shards[sh] {
				if c.State == "STARTED" {
					hasActive = true
					break
				}
			}
		}
		if !hasActive {
			writeError(w, &apierr.Error{
				Type:   "no_shard_available_action_exception",
				Status: 503,
				Reason: fmt.Sprintf("No shard available for [get [%s][%s]: routing [%s]]", idx.Name, id, routing),
			})
			return
		}
	}
	doc, ok := idx.DocSource(id)
	if !ok || !idx.RoutingMatches(id, routing) {
		writeError(w, &apierr.Error{Type: "resource_not_found_exception", Status: 404,
			Reason: "Document not found [" + idx.Name + "]/[" + id + "]"})
		return
	}
	if !idx.SourceEnabled() {
		writeError(w, &apierr.Error{Type: "resource_not_found_exception", Status: 404,
			Reason: "Source not found [" + idx.Name + "]/[" + id + "]"})
		return
	}
	includes, excludes, _, _ := sourceFilterFromQuery(r.URL.Query())
	mInc, mExc, _ := mappingSourceSpec(idx)
	if len(includes) == 0 && len(excludes) == 0 {
		includes, excludes = mInc, mExc
	}
	if raw, ok := idx.RawDocs[id]; ok && len(raw) > 0 {
		if len(includes) == 0 && len(excludes) == 0 {
			writeJSON(w, 200, ojson.Verbatim(raw))
			return
		}
		if filtered, ok2 := filterRawSource(raw, includes, excludes); ok2 {
			writeJSON(w, 200, ojson.Verbatim(filtered))
			return
		}
	}
	writeJSON(w, 200, jsonv.NormalizeNumbers(search.FilterSource(doc, includes, excludes)))
}

func (s *Server) handleDeleteDoc(w http.ResponseWriter, r *http.Request, name, id string) {
	access := scopedIndexAccess(r)
	defer s.lockScopedWrite(name, access)()
	if err := s.authorizeWriteTarget(access, name, documentDeleteAction, false); err != nil {
		writeError(w, err)
		return
	}
	if err := unknownParams(r, deleteDocParams); err != nil {
		writeError(w, err)
		return
	}
	rv, rerr := refreshValue(r)
	if rerr != nil {
		writeError(w, rerr)
		return
	}
	idx, apiErr := s.resolveWriteTarget(name)
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if idx.Closed {
		writeError(w, errIndexClosed(idx))
		return
	}
	if apiErr := writeBlockError(idx); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	routing := requestRouting(r)
	if idx.RoutingRequired() && routing == "" {
		writeError(w, routingMissing(idx, id))
		return
	}
	idx.EnsureDocState()
	if err := checkIfSeq(r, idx, id); err != nil {
		writeError(w, err)
		return
	}
	ver, verr := plannedVersion(idx, id, r)
	if verr != nil {
		writeError(w, verr)
		return
	}
	_, exists := idx.Docs[id]
	if exists && !idx.RoutingMatches(id, routing) {
		exists = false
	}
	if exists {
		idx.NoteWrite(id)
		if rv == "true" {
			defer idx.Refresh()
		}
	}
	delShard := idx.ShardFor(id, requestRouting(r))
	delTerm := idx.ShardPrimaryTerm(delShard)
	seq := idx.AllocSeqNo()
	idx.SeqNos[id] = seq
	idx.SetPrimaryTerm(id, delTerm)
	if !exists {
		idx.SetVersion(id, ver, false)
		resp := ojson.Object{
			{"_index", idx.Name}, {"_id", id}, {"_version", ver}, {"result", "not_found"},
			{"_shards", s.docWriteShardsAlloc(idx, delShard)},
			{"_seq_no", seq}, {"_primary_term", delTerm},
		}
		writeJSON(w, 404, resp)
		return
	}
	idx.DeleteDoc(id)
	s.markWalDoc(idx, id)
	delete(idx.Pending, id)
	delete(idx.RawDocs, id)
	mapping.RemoveDocValues(idx, id)
	idx.DeleteTotal++
	idx.Versions[id] = ver
	resp := ojson.Object{
		{"_index", idx.Name}, {"_id", id}, {"_version", ver}, {"result", "deleted"},
	}
	if rv == "true" {
		resp = append(resp, ojson.KV{"forced_refresh", true})
	}
	resp = append(resp, ojson.KV{"_shards", s.docWriteShardsAlloc(idx, delShard)},
		ojson.KV{"_seq_no", seq}, ojson.KV{"_primary_term", delTerm})
	writeJSON(w, 200, resp)
}
