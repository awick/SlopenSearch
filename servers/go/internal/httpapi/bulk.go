package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/ojson"
	"slopensearch/internal/search"
)

var (
	bulkAllowedMeta = map[string]bool{
		"_index": true, "_id": true, "routing": true, "version": true,
		"version_type": true, "if_seq_no": true, "if_primary_term": true, "pipeline": true,
		"require_alias": true, "retry_on_conflict": true, "_source": true,
	}
	bulkAllowedUpdate = map[string]bool{
		"doc": true, "upsert": true, "script": true,
		"scripted_upsert": true, "doc_as_upsert": true, "detect_noop": true,
		"_source": true, "retry_on_conflict": true,
	}
)

type bulkAction struct {
	line       int
	op         string
	meta       map[string]any
	indexName  string
	id         string
	idGiven    bool
	source     map[string]any
	sourceRaw  []byte
	sourceErr  *apierr.Error
	updateBody map[string]any
	updateErr  *apierr.Error

	// nonStdSource: the source line when it fails on a Jackson non-standard
	// token; the item error depends on the target index and pipeline.
	nonStdSource []byte
}

func readBulkBody(r *http.Request) ([]byte, error) {
	// Use Content-Length as a bounded allocation hint. The body can be longer
	// after decompression, so still read to EOF.
	if r.ContentLength <= 0 || r.ContentLength > 1<<20 {
		return io.ReadAll(r.Body)
	}
	var buf bytes.Buffer
	buf.Grow(int(r.ContentLength) + bytes.MinRead)
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

func (s *Server) handleBulk(w http.ResponseWriter, r *http.Request, pathIndex string) {
	raw, err := readBulkBody(r)
	if err != nil {
		writeError(w, apierr.BadRequest("failed to read bulk body"))
		return
	}
	if len(raw) == 0 {
		writeError(w, &apierr.Error{Type: "parse_exception", Status: 400, Reason: "request body is required"})
		return
	}
	if raw[len(raw)-1] != '\n' {
		writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "The bulk request must be terminated by a newline [\\n]"})
		return
	}
	estActions := bytes.Count(raw, []byte{'\n'}) / 2
	if estActions < 8 {
		estActions = 8
	}
	actions := make([]bulkAction, 0, estActions)
	var sourceReader bytes.Reader
	var sourceDecoder *json.Decoder
	lineNo := 0
	rem := raw
	nextLine := func() ([]byte, bool) {
		if len(rem) == 0 {
			return nil, false
		}
		lineNo++
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			line := rem
			rem = nil
			return line, true
		}
		line := rem[:nl]
		rem = rem[nl+1:]
		return line, true
	}
	for {
		rawLine, ok := nextLine()
		if !ok {
			break
		}
		line := bytes.TrimSuffix(rawLine, []byte{'\r'})
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] != '{' {
			found := "VALUE_STRING"
			switch trimmed[0] {
			case '[':
				found = "START_ARRAY"
			case ']':
				found = "END_ARRAY"
			default:
				if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
					found = "VALUE_NUMBER"
				}
			}
			writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: fmt.Sprintf("Malformed action/metadata line [%d], expected START_OBJECT but found [%s]", lineNo, found)})
			return
		}
		var op, idxName, id string
		var idGiven bool
		var meta map[string]any
		if fop, fidx, fid, fidGiven, fastOK := parseBulkActionFast(trimmed); fastOK {
			op = fop
			idxName = pathIndex
			if fidx != "" {
				idxName = fidx
			}
			id = fid
			idGiven = fidGiven
		} else {
			var perr *apierr.Error
			op, meta, perr = parseBulkActionLine(trimmed)
			if perr != nil {
				if t := mapping.FindNonStandardToken(line); t != nil {
					writeError(w, t.Cause())
					return
				}
				perr.Reason = fmt.Sprintf("Malformed action/metadata line [%d], %s", lineNo, perr.Reason)
				writeError(w, perr)
				return
			}
			switch op {
			case "index", "create", "delete", "update":
			default:
				writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("Malformed action/metadata line [%d], expected one of [create, delete, index, update] but found [%s]", lineNo, op)})
				return
			}
			for k := range meta {
				if !bulkAllowedMeta[k] {
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: fmt.Sprintf("Action/metadata line [%d] contains an unknown parameter [%s]", lineNo, k)})
					return
				}
			}
			if v, ok := meta["_source"]; ok {
				switch v.(type) {
				case []any:
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: "expected a simple value for field [_source] but found [START_ARRAY]"})
					return
				case map[string]any:
					writeError(w, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
						Reason: "expected a simple value for field [_source] but found [START_OBJECT]"})
					return
				}
			}
			idxName = pathIndex
			if v, ok := meta["_index"].(string); ok && v != "" {
				idxName = v
			}
			if v, ok := meta["_id"]; ok {
				idGiven = true
				id, _ = valueToScriptString(v)
			}
		}
		if idxName == "" {
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: index is missing;"})
			return
		}
		if (op == "delete" || op == "update") && !idGiven {
			writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
				Reason: "Validation Failed: 1: id is missing;"})
			return
		}
		a := bulkAction{line: lineNo, op: op, meta: meta, indexName: idxName, id: id, idGiven: idGiven}
		if op != "delete" {
			rawSrc, hasSrc := nextLine()
			if !hasSrc {
				writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: "Validation Failed: 1: no requests added;"})
				return
			}
			srcRaw := bytes.TrimSuffix(rawSrc, []byte{'\r'})
			srcTrimmed := bytes.TrimSpace(srcRaw)
			if len(srcTrimmed) == 0 {
				writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
					Reason: "Validation Failed: 1: no requests added;"})
				return
			}
			sourceReader.Reset(srcTrimmed)
			if sourceDecoder == nil {
				sourceDecoder = json.NewDecoder(&sourceReader)
				sourceDecoder.UseNumber()
			}
			var srcAny any
			start := sourceDecoder.InputOffset()
			err := sourceDecoder.Decode(&srcAny)
			// Reuse the decode buffer after consuming the entire line. Drop it
			// after an error, trailing input, or an unusually large source.
			if err != nil || sourceDecoder.InputOffset()-start != int64(len(srcTrimmed)) || len(srcTrimmed) > 64<<10 {
				sourceDecoder = nil
			}
			if err != nil {
				a.sourceErr = &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
					Reason:   "Failed to parse request body",
					CausedBy: &apierr.Error{Type: "json_parse_exception", Reason: err.Error()}}
				// Jackson's non-standard tokens: an update body is parsed with
				// the request and fails it; an index source fails its item.
				if t := mapping.FindNonStandardToken(srcRaw); t != nil {
					if op == "update" {
						writeError(w, t.ObjectParserError("UpdateRequest"))
						return
					}
					a.nonStdSource = srcRaw
				}
			} else {
				src, ok := srcAny.(map[string]any)
				if !ok {
					a.sourceErr = &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
						Reason: "Failed to parse request body"}
				} else if op == "update" {
					a.updateBody = src
					for k := range src {
						if !bulkAllowedUpdate[k] {
							writeError(w, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
								Reason: "[UpdateRequest] unknown field [" + k + "]"})
							return
						}
					}
					if _, ok := src["doc"].(map[string]any); !ok {
						if _, has := src["doc"]; has {
							a.updateErr = &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
								Reason: "[doc] must be an object"}
						}
					}
				} else {
					a.source = src
					a.sourceRaw = srcTrimmed
				}
			}
		}
		actions = append(actions, a)
	}
	if len(actions) == 0 {
		writeError(w, &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: no requests added;"})
		return
	}
	urlQuery := r.URL.Query()
	rv, _ := refreshValue(r)
	requireAliasURL := queryBool(r, "require_alias")
	urlRouting := urlQuery.Get("routing")
	urlPipeline := urlQuery.Get("pipeline")
	urlSource := urlQuery.Get("_source")
	hasErrors := false
	usedPipeline := urlPipeline != ""
	for _, a := range actions {
		if metaString(a.meta, "pipeline") != "" {
			usedPipeline = true
		}
	}
	const successPrefix = `{"took":1,"errors":false,"items":[`
	const errorPrefix = `{"took":1,"errors":true,"items":[`
	// Reserve space for the prefix so the serialized items stay in place once
	// we know whether any action failed.
	itemsBuf := make([]byte, len(successPrefix), len(successPrefix)+len(actions)*176+16)
	access := scopedIndexAccess(r)
	if fbBuf, fbErr, ok := s.tryFastBulkInto(itemsBuf, actions, rv, requireAliasURL, urlRouting, urlPipeline, access); ok {
		itemsBuf = fbBuf
		hasErrors = fbErr
	} else {
		func() {
			defer s.lockBulkWrite(actions)()
			for i, a := range actions {
				if i > 0 {
					itemsBuf = append(itemsBuf, ',')
				}
				var isErr bool
				itemsBuf, isErr = s.runBulkActionInto(itemsBuf, a, rv, requireAliasURL, urlRouting, urlPipeline, urlSource, access)
				if isErr {
					hasErrors = true
				}
			}
		}()
	}
	prefix := successPrefix
	if hasErrors {
		prefix = errorPrefix
	}
	respBuf := itemsBuf[len(successPrefix)-len(prefix):]
	copy(respBuf, prefix)
	respBuf = append(respBuf, ']')
	if usedPipeline {
		respBuf = append(respBuf, `,"ingest_took":0`...)
	}
	respBuf = append(respBuf, '}')
	writeJSON(w, 200, ojson.Verbatim(respBuf))
}

// parseBulkActionFast parses common action lines of the form
// {"index":{"_index":"...","_id":"..."}} without allocating a json.Decoder or
// metadata map. Returns ok=false for escaped strings, extra keys, or anything
// unusual so the caller falls back to parseBulkActionLine.
func parseBulkActionFast(b []byte) (op, idxName, id string, idGiven, ok bool) {
	skipWS := func(i int) int {
		for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
			i++
		}
		return i
	}
	readStr := func(i int) ([]byte, int, bool) {
		if i >= len(b) || b[i] != '"' {
			return nil, i, false
		}
		i++
		start := i
		for i < len(b) {
			c := b[i]
			if c == '"' {
				return b[start:i], i + 1, true
			}
			if c == '\\' || c < 0x20 {
				return nil, i, false
			}
			i++
		}
		return nil, i, false
	}
	i := skipWS(0)
	if i >= len(b) || b[i] != '{' {
		return "", "", "", false, false
	}
	i = skipWS(i + 1)
	opBytes, i, good := readStr(i)
	if !good {
		return "", "", "", false, false
	}
	switch string(opBytes) {
	case "index":
		op = "index"
	case "create":
		op = "create"
	case "delete":
		op = "delete"
	case "update":
		op = "update"
	default:
		return "", "", "", false, false
	}
	i = skipWS(i)
	if i >= len(b) || b[i] != ':' {
		return "", "", "", false, false
	}
	i = skipWS(i + 1)
	if i >= len(b) || b[i] != '{' {
		return "", "", "", false, false
	}
	i = skipWS(i + 1)
	first := true
	for i < len(b) && b[i] != '}' {
		if !first {
			if b[i] != ',' {
				return "", "", "", false, false
			}
			i = skipWS(i + 1)
		}
		first = false
		keyBytes, next, good := readStr(i)
		if !good {
			return "", "", "", false, false
		}
		i = skipWS(next)
		if i >= len(b) || b[i] != ':' {
			return "", "", "", false, false
		}
		i = skipWS(i + 1)
		valBytes, next, good := readStr(i)
		if !good {
			return "", "", "", false, false
		}
		switch string(keyBytes) {
		case "_index":
			idxName = string(valBytes)
		case "_id":
			id = string(valBytes)
			idGiven = true
		default:
			return "", "", "", false, false
		}
		i = skipWS(next)
	}
	if i >= len(b) || b[i] != '}' {
		return "", "", "", false, false
	}
	i = skipWS(i + 1)
	if i >= len(b) || b[i] != '}' {
		return "", "", "", false, false
	}
	i = skipWS(i + 1)
	if i != len(b) {
		return "", "", "", false, false
	}
	return op, idxName, id, idGiven, true
}

func parseBulkActionLine(line []byte) (string, map[string]any, *apierr.Error) {
	var all map[string]any
	if err := jsonv.Unmarshal(line, &all); err != nil {
		return "", nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: err.Error()}
	}
	if len(all) == 0 {
		return "", nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "expected action name"}
	}
	var op string
	if len(all) == 1 {
		for k := range all {
			op = k
		}
	} else {
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if _, err := dec.Token(); err != nil {
			return "", nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: err.Error()}
		}
		kt, err := dec.Token()
		if err != nil {
			return "", nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "expected action name"}
		}
		op, _ = kt.(string)
	}
	meta, _ := all[op].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	return op, meta, nil
}

func (s *Server) bulkResolve(name string, requireAlias bool) (*model.Index, *apierr.Error) {
	if requireAlias {
		if _, concrete := s.Indices[name]; concrete {
			return nil, &apierr.Error{Type: "index_not_found_exception", Status: 404,
				Reason: "no such index [" + name + "] and [require_alias] request flag is [true] and is not an alias",
				Fields: map[string]any{"index": name, "resource.type": "index_or_alias", "resource.id": name, "index_uuid": "_na_"}}
		}
		idx, err := s.resolveWriteTarget(name)
		if err != nil {
			if err.Type == "index_not_found_exception" {
				err.Reason = "no such index [" + name + "] and [require_alias] request flag is [true] and is not an alias"
			}
			return nil, err
		}
		return idx, nil
	}
	return s.resolveOrCreateWriteTarget(name)
}

func metaString(meta map[string]any, key string) string {
	if v, ok := meta[key]; ok {
		s, _ := valueToScriptString(v)
		return s
	}
	return ""
}

func metaBool(meta map[string]any, key string) bool {
	b, _ := meta[key].(bool)
	return b
}

func metaInt(meta map[string]any, key string) (int64, bool) {
	v, ok := meta[key]
	if !ok {
		return 0, false
	}
	if n, ok := jsonv.ToInt64(v); ok {
		return n, true
	}
	if f, ok := jsonv.ToFloat(v); ok {
		return int64(f), true
	}
	return 0, false
}

func bulkVersion(idx *model.Index, id string, meta map[string]any, exists bool) (int64, *apierr.Error) {
	old := idx.CurrentVersion(id)
	v, has := metaInt(meta, "version")
	vt := metaString(meta, "version_type")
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

func bulkIfSeq(idx *model.Index, id string, meta map[string]any) *apierr.Error {
	seq, hasSeq := metaInt(meta, "if_seq_no")
	term, hasTerm := metaInt(meta, "if_primary_term")
	if !hasSeq && !hasTerm {
		return nil
	}
	if hasSeq != hasTerm {
		return &apierr.Error{Type: "action_request_validation_exception", Status: 400,
			Reason: "Validation Failed: 1: ifSeqNo and ifPrimaryTerm must be set together;"}
	}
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

var bulkDefaultShards = ojson.Object{{"total", 1}, {"successful", 1}, {"failed", 0}}

func bulkItem(op, index, id string, version, seq, term int64, result string, status int, forced bool) ojson.Object {
	if forced {
		return ojson.Object{
			{"_index", index}, {"_id", id}, {"_version", version}, {"result", result},
			{"forced_refresh", true},
			{"_shards", bulkDefaultShards}, {"_seq_no", seq}, {"_primary_term", term}, {"status", status},
		}
	}
	return ojson.Object{
		{"_index", index}, {"_id", id}, {"_version", version}, {"result", result},
		{"_shards", bulkDefaultShards}, {"_seq_no", seq}, {"_primary_term", term}, {"status", status},
	}
}

func bulkErrItem(op, index string, id any, e *apierr.Error) ojson.Object {
	return ojson.Object{{op, ojson.Object{
		{"_index", index}, {"_id", id}, {"status", e.Status}, {"error", bulkCause(e)},
	}}}
}

func bulkCause(e *apierr.Error) map[string]any {
	m := map[string]any{"type": e.Type, "reason": e.Reason}
	for k, v := range e.Fields {
		m[k] = v
	}
	if e.CausedBy != nil {
		m["caused_by"] = bulkCause(e.CausedBy)
	}
	return m
}

func bulkOKItem(op string, body ojson.Object) ojson.Object {
	return ojson.Object{{op, body}}
}

func appendBulkJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c >= 0x80 {
			b, _ := json.Marshal(s)
			return append(dst, b...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	dst = append(dst, '"')
	return dst
}

func appendBulkOKItem(dst []byte, op, index, id string, version, seq, term int64, result string, status int, forced bool, totalShards, succShards int) []byte {
	dst = append(dst, '{')
	dst = appendBulkJSONString(dst, op)
	dst = append(dst, `:{"_index":`...)
	dst = appendBulkJSONString(dst, index)
	dst = append(dst, `,"_id":`...)
	dst = appendBulkJSONString(dst, id)
	dst = append(dst, `,"_version":`...)
	dst = strconv.AppendInt(dst, version, 10)
	dst = append(dst, `,"result":`...)
	dst = appendBulkJSONString(dst, result)
	if forced {
		dst = append(dst, `,"forced_refresh":true`...)
	}
	dst = append(dst, `,"_shards":{"total":`...)
	dst = strconv.AppendInt(dst, int64(totalShards), 10)
	dst = append(dst, `,"successful":`...)
	dst = strconv.AppendInt(dst, int64(succShards), 10)
	dst = append(dst, `,"failed":0},"_seq_no":`...)
	dst = strconv.AppendInt(dst, seq, 10)
	dst = append(dst, `,"_primary_term":`...)
	dst = strconv.AppendInt(dst, term, 10)
	dst = append(dst, `,"status":`...)
	dst = strconv.AppendInt(dst, int64(status), 10)
	dst = append(dst, '}', '}')
	return dst
}

// tryFastBulkInto prepares DocValues and compact raw sources outside the
// index write lock when all actions are plain index/create operations against
// one existing, static-mapping index, then commits them under a brief lock.
// Returns (nil, false, false) to fall back to the general locked loop.
func (s *Server) tryFastBulkInto(
	dst []byte, actions []bulkAction, rv string, requireAliasURL bool,
	urlRouting, urlPipeline string, access *indexAccess,
) ([]byte, bool, bool) {
	if len(actions) < 8 || requireAliasURL || urlPipeline != "" && urlPipeline != "_none" || access != nil {
		return nil, false, false
	}
	if s.clusterSnapshot().MultiNode {
		return nil, false, false
	}
	target := actions[0].indexName
	if target == "" {
		return nil, false, false
	}
	for i := range actions {
		a := &actions[i]
		if a.indexName != target || (a.op != "index" && a.op != "create") ||
			a.sourceErr != nil || a.nonStdSource != nil || a.updateErr != nil ||
			(a.idGiven && a.id == "") || len(a.meta) > 0 {
			return nil, false, false
		}
	}

	// Snapshot index schema under a brief read lock.
	var (
		origUUID     string
		origMapVer   int64
		origMappings map[string]any
		shell        *model.Index
		knnEnabled   bool
	)
	s.mu.RLock()
	idx, ok := s.Indices[target]
	if ok {
		idx.Mu.RLock()
		defaultPipe, _ := idx.Settings["index.default_pipeline"].(string)
		finalPipe, _ := idx.Settings["index.final_pipeline"].(string)
		noPipeline := (defaultPipe == "" || defaultPipe == "_none") &&
			(finalPipe == "" || finalPipe == "_none")
		if idx.Closed || writeBlockError(idx) != nil || idx.DataStream != "" ||
			!noPipeline || (idx.RoutingRequired() && urlRouting == "") {
			ok = false
		} else {
			origUUID = idx.UUID
			origMapVer = idx.MappingVersion
			origMappings = jsonv.DeepCopy(idx.Mappings).(map[string]any)
			shell = model.NewIndex(idx.Name)
			shell.UUID = idx.UUID
			shell.Mappings = jsonv.DeepCopy(idx.Mappings).(map[string]any)
			shell.Settings = jsonv.DeepCopy(idx.Settings).(map[string]any)
			for k, v := range idx.FieldTypes {
				shell.FieldTypes[k] = v
			}
			shell.DocValues = make(map[string]model.DocFieldValues, len(actions))
			shell.DocIgnored = make(map[string][]string)
			knnEnabled = mapping.IndexKnnEnabled(idx)
		}
		idx.Mu.RUnlock()
	}
	s.mu.RUnlock()
	if !ok || shell == nil {
		return nil, false, false
	}

	// Precompute DocValues completely outside the write lock (runs in parallel
	// across concurrent bulk clients).
	type preparedDoc struct {
		dv         model.DocFieldValues
		ignored    []string
		compactRaw []byte
	}
	props := mapping.EnsureProperties(shell.Mappings)
	// Reject percolator / join fields so full validation runs on the normal path.
	for _, rawDef := range props {
		if def, isMap := rawDef.(map[string]any); isMap {
			if ft, _ := def["type"].(string); ft == "percolator" || ft == "join" {
				return nil, false, false
			}
		}
	}
	prepared := make([]preparedDoc, len(actions))
	for i := range actions {
		src := actions[i].source
		if src == nil {
			src = map[string]any{}
		}
		if mappingShapeConflict(props, src) != nil ||
			checkDynamicStrict(shell, props, src) != nil ||
			mergeMappingForIndex(shell, props, src) != nil {
			return nil, false, false
		}
		tmpID := strconv.Itoa(i)
		if mapping.ComputeDocValues(shell, tmpID, src) != nil {
			return nil, false, false
		}
		dv := shell.DocValues[tmpID]
		delete(shell.DocValues, tmpID)
		ig := shell.DocIgnored[tmpID]
		delete(shell.DocIgnored, tmpID)
		var rawCopy []byte
		if len(actions[i].sourceRaw) > 0 && !knnEnabled && len(ig) == 0 {
			rawCopy = append([]byte(nil), actions[i].sourceRaw...)
		}
		prepared[i] = preparedDoc{dv: dv, ignored: ig, compactRaw: rawCopy}
	}
	if !reflect.DeepEqual(shell.Mappings, origMappings) {
		// Dynamic mapping changed; fall back so mapping merge & version bump run normally.
		return nil, false, false
	}

	// Commit precomputed docs under a brief single-index write lock.
	unlock := s.lockSingleIndexWrite(target)
	defer unlock()
	idx, ok = s.Indices[target]
	if !ok || idx.UUID != origUUID || idx.MappingVersion != origMapVer ||
		idx.Closed || writeBlockError(idx) != nil || idx.DataStream != "" {
		return nil, false, false
	}
	idx.EnsureDocState()
	if idx.DocValues == nil {
		idx.DocValues = make(map[string]model.DocFieldValues, len(actions))
	}
	if idx.DocIgnored == nil {
		idx.DocIgnored = make(map[string][]string)
	}
	hasErrors := false
	refreshEach := rv == "true" || rv == "wait_for"
	for i := range actions {
		if i > 0 {
			dst = append(dst, ',')
		}
		a := &actions[i]
		p := &prepared[i]
		id := a.id
		if id == "" {
			id = randomID20(s)
		}
		_, exists := idx.Docs[id]
		if a.op == "create" && exists {
			hasErrors = true
			dst = append(dst, ojson.Marshal(bulkErrItem("create", idx.Name, id, versionConflict(idx, id,
				fmt.Sprintf("[%s]: version conflict, document already exists (current version [%d])", id, idx.CurrentVersion(id)))))...)
			continue
		}
		ver := idx.CurrentVersion(id) + 1
		idx.NoteWrite(id)
		idx.TrackPostingWrite(id)
		idx.DocValues[id] = p.dv
		idx.DVGen++
		if len(p.ignored) > 0 {
			idx.DocIgnored[id] = p.ignored
		} else {
			delete(idx.DocIgnored, id)
		}
		if !exists {
			idx.AppendOrder(id)
		}
		if p.compactRaw != nil {
			idx.SetCompactDoc(id, p.compactRaw)
		} else {
			src := a.source
			if src == nil {
				src = map[string]any{}
			}
			idx.SetDoc(id, src)
		}
		s.markWalDoc(idx, id)
		delete(idx.RawDocs, id)
		idx.SetVersion(id, ver, true)
		seq := idx.AllocSeqNo()
		idx.SeqNos[id] = seq
		idx.SetPrimaryTerm(id, 1)
		idx.IndexTotal++
		if urlRouting != "" {
			idx.Routing[id] = urlRouting
		} else {
			delete(idx.Routing, id)
		}
		if !refreshEach {
			src := a.source
			if src == nil {
				src = map[string]any{}
			}
			idx.MarkPending(id, src, exists)
		}
		result := "created"
		status := 201
		if exists {
			result = "updated"
			status = 200
		}
		dst = appendBulkOKItem(dst, a.op, idx.Name, id, ver, seq, 1, result, status, rv == "true", 1, 1)
	}
	if refreshEach {
		idx.Refresh()
	}
	return dst, hasErrors, true
}

func (s *Server) runBulkActionInto(dst []byte, a bulkAction, rv string, requireAliasURL bool, urlRouting, urlPipeline, urlSource string, access *indexAccess) ([]byte, bool) {
	if err := s.authorizeWriteTarget(access, a.indexName, bulkDocumentAction(a.op), true); err != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, a.indexName, a.id, err))...), true
	}
	if a.sourceErr == nil && a.nonStdSource == nil && a.updateErr == nil && (a.op == "index" || a.op == "create") && !(a.idGiven && a.id == "") {
		requireAlias := metaBool(a.meta, "require_alias") || requireAliasURL
		idx, apiErr := s.bulkResolve(a.indexName, requireAlias)
		if apiErr != nil {
			var id any = a.id
			if apiErr.Type == "invalid_index_name_exception" {
				id = nil
			}
			return append(dst, ojson.Marshal(bulkErrItem(a.op, a.indexName, id, apiErr))...), true
		}
		if idx.Closed {
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, a.id, errIndexClosed(idx)))...), true
		}
		if berr := writeBlockError(idx); berr != nil {
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, a.id, berr))...), true
		}
		idx.EnsureDocState()
		routing := metaString(a.meta, "routing")
		if routing == "" {
			routing = urlRouting
		}
		if routing == "" {
			routing = aliasRoutingFor(idx, a.indexName)
		}
		if idx.RoutingRequired() && routing == "" {
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, a.id, routingMissing(idx, a.id)))...), true
		}
		id := a.id
		if id == "" {
			id = randomID20(s)
		}
		return s.runBulkIndexInto(dst, idx, a, id, routing, rv, urlPipeline, access)
	}
	item, isErr := s.runBulkAction(a, rv, requireAliasURL, urlRouting, urlPipeline, urlSource, access)
	return append(dst, ojson.Marshal(item)...), isErr
}

func (s *Server) runBulkIndexInto(dst []byte, idx *model.Index, a bulkAction, id, routing, rv, urlPipeline string, access *indexAccess) ([]byte, bool) {
	if snap := s.clusterSnapshot(); snap.MultiNode {
		sh := idx.ShardFor(id, routing)
		alloc := s.indexAllocation(idx)
		primActive := false
		if sh >= 0 && sh < len(alloc.Shards) {
			for _, c := range alloc.Shards[sh] {
				if c.Primary && c.State == "STARTED" {
					primActive = true
					break
				}
			}
		}
		if !primActive {
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, &apierr.Error{
				Type:   "unavailable_shards_exception",
				Status: 503,
				Reason: fmt.Sprintf("[%s][%d] primary shard is not active Timeout: [1m]", idx.Name, sh),
			}))...), true
		}
	}
	_, exists := idx.Docs[id]
	if a.op == "create" && exists {
		return append(dst, ojson.Marshal(bulkErrItem("create", idx.Name, id, versionConflict(idx, id,
			fmt.Sprintf("[%s]: version conflict, document already exists (current version [%d])", id, idx.CurrentVersion(id)))))...), true
	}
	if err := bulkIfSeq(idx, id, a.meta); err != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, err))...), true
	}
	ver, err := bulkVersion(idx, id, a.meta, exists)
	if err != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, err))...), true
	}
	pipeline := metaString(a.meta, "pipeline")
	if pipeline == "" {
		pipeline = urlPipeline
	}
	if pipeline != "" && pipeline != "_none" {
		if _, ok := s.IngestPipelines[pipeline]; !ok {
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "pipeline with id [" + pipeline + "] does not exist"}))...), true
		}
	}
	source := a.source
	if source == nil {
		source = map[string]any{}
	}
	defaultPipe, _ := idx.Settings["index.default_pipeline"].(string)
	finalPipe, _ := idx.Settings["index.final_pipeline"].(string)
	noPipeline := (pipeline == "" || pipeline == "_none") &&
		(defaultPipe == "" || defaultPipe == "_none") &&
		(finalPipe == "" || finalPipe == "_none")
	src := source
	if !noPipeline {
		params := map[string]any{}
		if pipeline != "" {
			params["pipeline"] = pipeline
		}
		var apiErr *apierr.Error
		src, apiErr = s.ingest.Apply(idx, source, params)
		if apiErr != nil {
			if apiErr.Type == "drop_processor_exception" {
				item := map[string]any{a.op: map[string]any{"_index": idx.Name, "_id": id, "_version": -3,
					"result": "noop", "status": 200, "_shards": map[string]any{"total": 0, "successful": 0, "failed": 0}}}
				return append(dst, ojson.Marshal(item)...), false
			}
			return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, apiErr))...), true
		}
		if target, _ := params["_index"].(string); access != nil && target != "" && target != idx.Name {
			if err := s.authorizeWriteTarget(access, target, documentIndexAction, true); err != nil {
				return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, err))...), true
			}
		}
	}
	if derr := validatePercolatorDocs(idx, src, nil); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	if derr := validateJoinDoc(idx, src, routing); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	props := mapping.EnsureProperties(idx.Mappings)
	if derr := mappingShapeConflict(props, src); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	if derr := checkDynamicStrict(idx, props, src); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	if derr := mergeMappingForIndex(idx, props, src); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	if derr := mapping.ComputeDocValues(idx, id, src); derr != nil {
		return append(dst, ojson.Marshal(bulkErrItem(a.op, idx.Name, id, derr))...), true
	}
	if !exists {
		idx.AppendOrder(id)
	}
	if noPipeline && len(a.sourceRaw) > 0 && !mapping.IndexKnnEnabled(idx) && len(idx.DocIgnored[id]) == 0 {
		idx.SetCompactDoc(id, append([]byte(nil), a.sourceRaw...))
	} else {
		idx.SetDoc(id, src)
	}
	s.markWalDoc(idx, id)
	delete(idx.RawDocs, id)
	idx.SetVersion(id, ver, true)
	seq := idx.AllocSeqNo()
	idx.SeqNos[id] = seq
	idx.SetPrimaryTerm(id, 1)
	idx.IndexTotal++
	if routing != "" {
		idx.Routing[id] = routing
	} else {
		delete(idx.Routing, id)
	}
	if rv == "true" || rv == "wait_for" {
		idx.Refresh()
	} else {
		idx.MarkPending(id, src, exists)
	}
	result := "created"
	status := 201
	if exists {
		result = "updated"
		status = 200
	}
	shTotal, shSucc := 1, 1
	pt := int64(1)
	if snap := s.clusterSnapshot(); snap.MultiNode {
		sh := idx.ShardFor(id, routing)
		pt = idx.ShardPrimaryTerm(sh)
		idx.SetPrimaryTerm(id, pt)
		alloc := s.indexAllocation(idx)
		if sh >= 0 && sh < len(alloc.Shards) {
			shTotal = 0
			shSucc = 0
			for _, c := range alloc.Shards[sh] {
				shTotal++
				if c.State == "STARTED" {
					shSucc++
				}
			}
		}
	}
	return appendBulkOKItem(dst, a.op, idx.Name, id, ver, seq, pt, result, status, rv == "true", shTotal, shSucc), false
}

func (s *Server) runBulkAction(a bulkAction, rv string, requireAliasURL bool, urlRouting, urlPipeline, urlSource string, access *indexAccess) (any, bool) {
	if a.sourceErr != nil && a.nonStdSource == nil {
		return bulkErrItem(a.op, a.indexName, a.id, a.sourceErr), true
	}
	if a.updateErr != nil {
		return bulkErrItem("update", a.indexName, a.id, a.updateErr), true
	}
	if a.idGiven && a.id == "" && a.op != "delete" && a.op != "update" {
		return bulkErrItem(a.op, a.indexName, "", &apierr.Error{Type: "illegal_argument_exception", Status: 400,
			Reason: "if _id is specified it must not be empty"}), true
	}
	requireAlias := metaBool(a.meta, "require_alias") || requireAliasURL
	idx, apiErr := s.bulkResolve(a.indexName, requireAlias)
	if apiErr != nil {
		var id any = a.id
		if apiErr.Type == "invalid_index_name_exception" {
			id = nil
		}
		return bulkErrItem(a.op, a.indexName, id, apiErr), true
	}
	if idx.Closed {
		return bulkErrItem(a.op, idx.Name, a.id, errIndexClosed(idx)), true
	}
	if berr := writeBlockError(idx); berr != nil {
		return bulkErrItem(a.op, idx.Name, a.id, berr), true
	}
	idx.EnsureDocState()
	routing := metaString(a.meta, "routing")
	if routing == "" {
		routing = urlRouting
	}
	if routing == "" {
		routing = aliasRoutingFor(idx, a.indexName)
	}
	if idx.RoutingRequired() && routing == "" {
		return bulkErrItem(a.op, idx.Name, a.id, routingMissing(idx, a.id)), true
	}
	id := a.id
	if id == "" && a.op != "delete" && a.op != "update" {
		id = randomID20(s)
	}
	switch a.op {
	case "delete":
		exists := false
		if _, ok := idx.Docs[id]; ok && idx.RoutingMatches(id, routing) {
			exists = true
		}
		if err := bulkIfSeq(idx, id, a.meta); err != nil {
			return bulkErrItem("delete", idx.Name, id, err), true
		}
		ver, err := bulkVersion(idx, id, a.meta, exists)
		if err != nil {
			return bulkErrItem("delete", idx.Name, id, err), true
		}
		if exists {
			idx.NoteWrite(id)
			if rv == "true" {
				defer idx.Refresh()
			}
		}
		seq := idx.AllocSeqNo()
		idx.SeqNos[id] = seq
		idx.SetPrimaryTerm(id, 1)
		idx.SetVersion(id, ver, false)
		if !exists {
			return bulkOKItem("delete", bulkItem("delete", idx.Name, id, ver, seq, 1, "not_found", 404, false)), false
		}
		idx.DeleteDoc(id)
		s.markWalDoc(idx, id)
		delete(idx.Pending, id)
		delete(idx.RawDocs, id)
		mapping.RemoveDocValues(idx, id)
		idx.DeleteTotal++
		return bulkOKItem("delete", bulkItem("delete", idx.Name, id, ver, seq, 1, "deleted", 200, false)), false
	case "update":
		return s.runBulkUpdate(idx, a, id, routing, rv, urlSource)
	default:
		return s.runBulkIndex(idx, a, id, routing, rv, urlPipeline, access)
	}
}

func (s *Server) runBulkIndex(idx *model.Index, a bulkAction, id, routing, rv, urlPipeline string, access *indexAccess) (any, bool) {
	_, exists := idx.Docs[id]
	if a.op == "create" && exists {
		return bulkErrItem("create", idx.Name, id, versionConflict(idx, id,
			fmt.Sprintf("[%s]: version conflict, document already exists (current version [%d])", id, idx.CurrentVersion(id)))), true
	}
	if err := bulkIfSeq(idx, id, a.meta); err != nil {
		return bulkErrItem(a.op, idx.Name, id, err), true
	}
	ver, err := bulkVersion(idx, id, a.meta, exists)
	if err != nil {
		return bulkErrItem(a.op, idx.Name, id, err), true
	}
	pipeline := metaString(a.meta, "pipeline")
	if pipeline == "" {
		pipeline = urlPipeline
	}
	if pipeline != "" && pipeline != "_none" {
		if _, ok := s.IngestPipelines[pipeline]; !ok {
			return bulkErrItem(a.op, idx.Name, id, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: "pipeline with id [" + pipeline + "] does not exist"}), true
		}
	}
	if a.nonStdSource != nil {
		return bulkErrItem(a.op, idx.Name, id, nonStdDocError(idx, id, pipeline, a.nonStdSource)), true
	}
	source := a.source
	if source == nil {
		source = map[string]any{}
	}
	defaultPipe, _ := idx.Settings["index.default_pipeline"].(string)
	finalPipe, _ := idx.Settings["index.final_pipeline"].(string)
	noPipeline := (pipeline == "" || pipeline == "_none") &&
		(defaultPipe == "" || defaultPipe == "_none") &&
		(finalPipe == "" || finalPipe == "_none")
	src := source
	if !noPipeline {
		params := map[string]any{}
		if pipeline != "" {
			params["pipeline"] = pipeline
		}
		var apiErr *apierr.Error
		src, apiErr = s.ingest.Apply(idx, source, params)
		if apiErr != nil {
			if apiErr.Type == "drop_processor_exception" {
				return map[string]any{a.op: map[string]any{"_index": idx.Name, "_id": id, "_version": -3,
					"result": "noop", "status": 200, "_shards": map[string]any{"total": 0, "successful": 0, "failed": 0}}}, false
			}
			return bulkErrItem(a.op, idx.Name, id, apiErr), true
		}
		if target, _ := params["_index"].(string); access != nil && target != "" && target != idx.Name {
			if err := s.authorizeWriteTarget(access, target, documentIndexAction, true); err != nil {
				return bulkErrItem(a.op, idx.Name, id, err), true
			}
		}
	}
	if derr := validatePercolatorDocs(idx, src, nil); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	if derr := validateJoinDoc(idx, src, routing); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	props := mapping.EnsureProperties(idx.Mappings)
	if derr := mappingShapeConflict(props, src); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	if derr := checkDynamicStrict(idx, props, src); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	if derr := mergeMappingForIndex(idx, props, src); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	if derr := mapping.ComputeDocValues(idx, id, src); derr != nil {
		return bulkErrItem(a.op, idx.Name, id, derr), true
	}
	if !exists {
		idx.AppendOrder(id)
	}
	if noPipeline && len(a.sourceRaw) > 0 && !mapping.IndexKnnEnabled(idx) && len(idx.DocIgnored[id]) == 0 {
		idx.SetCompactDoc(id, append([]byte(nil), a.sourceRaw...))
	} else {
		idx.SetDoc(id, src)
	}
	s.markWalDoc(idx, id)
	delete(idx.RawDocs, id)
	idx.SetVersion(id, ver, true)
	seq := idx.AllocSeqNo()
	idx.SeqNos[id] = seq
	idx.SetPrimaryTerm(id, 1)
	idx.IndexTotal++
	if routing != "" {
		idx.Routing[id] = routing
	} else {
		delete(idx.Routing, id)
	}
	if rv == "true" || rv == "wait_for" {
		idx.Refresh()
	} else {
		idx.MarkPending(id, src, exists)
	}
	result := "created"
	status := 201
	if exists {
		result = "updated"
		status = 200
	}
	return bulkOKItem(a.op, bulkItem(a.op, idx.Name, id, ver, seq, 1, result, status, rv == "true")), false
}

func (s *Server) runBulkUpdate(idx *model.Index, a bulkAction, id, routing, rv, urlSource string) (any, bool) {
	body := a.updateBody
	docPatch, _ := body["doc"].(map[string]any)
	script, hasScript := body["script"]
	upsert, hasUpsert := body["upsert"].(map[string]any)
	docAsUpsert, _ := body["doc_as_upsert"].(bool)
	scriptedUpsert, _ := body["scripted_upsert"].(bool)
	detectNoop := true
	if b, ok := body["detect_noop"].(bool); ok {
		detectNoop = b
	}
	old, exists := idx.DocSource(id)
	if exists && !idx.RoutingMatches(id, routing) {
		exists = false
	}
	if !exists {
		if !hasUpsert && !docAsUpsert {
			return bulkErrItem("update", idx.Name, id, &apierr.Error{Type: "document_missing_exception", Status: 404,
				Reason: "[" + id + "]: document missing", Fields: map[string]any{"index": idx.Name, "shard": "0"}}), true
		}
		var src map[string]any
		if docAsUpsert {
			src = deepCopyMap(docPatch)
		} else {
			src = deepCopyMap(upsert)
		}
		op := "index"
		if hasScript && scriptedUpsert {
			res, serr := runUpdateScript(script, src, idx.Name, id, 0)
			if serr != nil {
				return bulkErrItem("update", idx.Name, id, serr), true
			}
			op, src = res.op, res.source
		}
		if op == "none" || op == "noop" {
			it := bulkItem("update", idx.Name, id, -1, 0, 1, "noop", 200, false)
			return bulkOKItem("update", it), false
		}
		props := mapping.EnsureProperties(idx.Mappings)
		if derr := mappingShapeConflict(props, src); derr != nil {
			return bulkErrItem("update", idx.Name, id, derr), true
		}
		if derr := mergeMappingForIndex(idx, props, src); derr != nil {
			return bulkErrItem(a.op, idx.Name, id, derr), true
		}
		if derr := mapping.ComputeDocValues(idx, id, src); derr != nil {
			return bulkErrItem("update", idx.Name, id, derr), true
		}
		idx.AppendOrder(id)
		idx.SetDoc(id, src)
		s.markWalDoc(idx, id)
		delete(idx.RawDocs, id)
		idx.SetVersion(id, 1, true)
		seq := idx.AllocSeqNo()
		idx.SeqNos[id] = seq
		idx.SetPrimaryTerm(id, 1)
		idx.IndexTotal++
		if routing != "" {
			idx.Routing[id] = routing
		}
		if rv == "true" || rv == "wait_for" {
			idx.Refresh()
		} else {
			idx.Pending[id] = src
		}
		it := bulkItem("update", idx.Name, id, 1, seq, 1, "created", 201, rv == "true")
		if get, ok := bulkGetObject(idx, id, src, seq, a.meta, body, urlSource); ok {
			it = append(it, ojson.KV{"get", get})
		}
		return bulkOKItem("update", it), false
	}
	newDoc := deepCopyMap(old)
	op := "index"
	if hasScript {
		res, serr := runUpdateScript(script, newDoc, idx.Name, id, idx.CurrentVersion(id))
		if serr != nil {
			return bulkErrItem("update", idx.Name, id, serr), true
		}
		op, newDoc = res.op, res.source
	} else {
		deepMergeDoc(newDoc, docPatch)
	}
	if op == "delete" {
		idx.NoteWrite(id)
		if rv == "true" {
			defer idx.Refresh()
		}
		ver := idx.CurrentVersion(id) + 1
		seq := idx.AllocSeqNo()
		idx.DeleteDoc(id)
		s.markWalDoc(idx, id)
		delete(idx.Pending, id)
		delete(idx.RawDocs, id)
		mapping.RemoveDocValues(idx, id)
		idx.DeleteTotal++
		idx.Versions[id] = ver
		idx.SeqNos[id] = seq
		return bulkOKItem("update", bulkItem("update", idx.Name, id, ver, seq, 1, "deleted", 200, false)), false
	}
	// detect_noop applies to a partial doc, not to a script
	if op == "none" || op == "noop" || (detectNoop && !hasScript && reflectDeepEqual(old, newDoc)) {
		it := bulkItem("update", idx.Name, id, idx.CurrentVersion(id), idx.SeqNos[id], 1, "noop", 200, false)
		if get, ok := bulkGetObject(idx, id, old, idx.SeqNos[id], a.meta, body, urlSource); ok {
			it = append(it, ojson.KV{"get", get})
		}
		return bulkOKItem("update", it), false
	}
	props := mapping.EnsureProperties(idx.Mappings)
	if derr := mappingShapeConflict(props, newDoc); derr != nil {
		return bulkErrItem("update", idx.Name, id, derr), true
	}
	if derr := mergeMappingForIndex(idx, props, newDoc); derr != nil {
		return bulkErrItem("update", idx.Name, id, derr), true
	}
	if derr := mapping.ComputeDocValues(idx, id, newDoc); derr != nil {
		return bulkErrItem("update", idx.Name, id, derr), true
	}
	ver := idx.CurrentVersion(id) + 1
	seq := idx.AllocSeqNo()
	idx.SetDoc(id, newDoc)
	s.markWalDoc(idx, id)
	delete(idx.RawDocs, id)
	idx.SetVersion(id, ver, true)
	idx.SeqNos[id] = seq
	idx.SetPrimaryTerm(id, 1)
	idx.IndexTotal++
	if rv == "true" || rv == "wait_for" {
		idx.Refresh()
	} else {
		idx.MarkPending(id, newDoc, true)
	}
	it := bulkItem("update", idx.Name, id, ver, seq, 1, "updated", 200, rv == "true")
	if get, ok := bulkGetObject(idx, id, newDoc, seq, a.meta, body, urlSource); ok {
		it = append(it, ojson.KV{"get", get})
	}
	return bulkOKItem("update", it), false
}

func bulkGetObject(idx *model.Index, id string, src map[string]any, seq int64, meta, body map[string]any, urlSource string) (ojson.Object, bool) {
	requested := false
	if v, ok := meta["_source"]; ok {
		if b, isBool := v.(bool); isBool && b {
			requested = true
		}
	}
	if v, ok := body["_source"]; ok {
		if b, isBool := v.(bool); isBool && b {
			requested = true
		}
	}
	if urlSource != "" {
		requested = true
	}
	if !requested {
		return nil, false
	}
	includes, excludes := []string(nil), []string(nil)
	if urlSource != "" {
		includes = search.SplitSourceList(urlSource)
	}
	out := ojson.Object{{"_seq_no", seq}, {"_primary_term", int64(1)}, {"found", true}}
	if idx.SourceEnabled() {
		out = append(out, ojson.KV{"_source", search.FilterSource(src, includes, excludes)})
	}
	return out, true
}

func reflectDeepEqual(a, b any) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(ab) == string(bb)
}
