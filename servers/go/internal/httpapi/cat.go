package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/wildcard"
)

const catRootListing = `=^.^=
/_cat/allocation
/_cat/segment_replication
/_cat/segment_replication/{index}
/_cat/shards
/_cat/shards/{index}
/_cat/cluster_manager
/_cat/nodes
/_cat/tasks
/_cat/indices
/_cat/indices/{index}
/_cat/segments
/_cat/segments/{index}
/_cat/count
/_cat/count/{index}
/_cat/recovery
/_cat/recovery/{index}
/_cat/health
/_cat/pending_tasks
/_cat/aliases
/_cat/aliases/{alias}
/_cat/thread_pool
/_cat/thread_pool/{thread_pools}
/_cat/plugins
/_cat/fielddata
/_cat/fielddata/{fields}
/_cat/nodeattrs
/_cat/repositories
/_cat/snapshots/{repository}
/_cat/templates
/_cat/pit_segments
/_cat/pit_segments/{pit_id}
`

type catCol struct {
	key       string
	aliases   []string
	desc      string
	numeric   bool
	noDefault bool
}

type catRow struct {
	display []string
	values  map[string]any
}

var catBaseParams = map[string]bool{
	"v": true, "help": true, "h": true, "s": true, "format": true, "pretty": true,
	"bytes": true, "local": true, "cluster_manager_timeout": true, "master_timeout": true,
	"expand_wildcards": true, "ignore_unavailable": true, "ts": true, "full_id": true,
	"label": true, "index": true, "actions": true, "detailed": true, "group_by": true,
	"node_id": true, "pri": true, "name": true, "health": true, "include_unloaded_segments": true,
	"error_trace": true, "filter_path": true, "source": true, "time": true,
}

func (s *Server) handleCat(w http.ResponseWriter, r *http.Request, rest []string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, r, "GET")
		return
	}
	if len(rest) == 0 {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(200)
		w.Write([]byte(catRootListing))
		return
	}
	endpoint := rest[0]
	spec := ""
	if len(rest) >= 2 {
		spec = rest[1]
	}
	if len(rest) > 2 {
		writeNoHandler(w, r)
		return
	}
	known := map[string]bool{}
	for k, v := range catBaseParams {
		known[k] = v
	}
	switch endpoint {
	case "indices":
		known["creation_date"] = true
	case "health":
		known["epoch"] = true
		known["timestamp"] = true
	case "thread_pool":
		known["size"] = true
	case "shards":
	case "nodes":
	case "cluster_manager", "master":
	case "aliases":
	case "count":
	case "segments":
	case "allocation":
	case "recovery":
		known["active_only"] = true
	case "templates":
	case "nodeattrs":
	case "plugins":
	case "pending_tasks":
	case "repositories":
	case "fielddata":
	case "tasks":
	default:
		writeNoHandler(w, r)
		return
	}
	if v, ok := r.URL.Query()["v"]; ok {
		val := ""
		if len(v) > 0 {
			val = v[0]
		}
		if val != "" && val != "true" && val != "false" {
			writeError(w, &apierr.Error{Type: "options_parse_exception",
				Reason: "Failed to parse value [" + val + "] as only [true] or [false] are allowed.", Status: 400})
			return
		}
	}
	if paramBool(r, "help") {
		if spec != "" {
			writeError(w, apierr.BadRequest("request ["+r.URL.Path+"] contains unrecognized parameter: [index]"))
			return
		}
		s.writeCatHelp(w, r, endpoint)
		return
	}
	for name := range r.URL.Query() {
		if !known[name] {
			writeError(w, apierr.BadRequest("request ["+r.URL.Path+"] contains unrecognized parameter: ["+name+"]"))
			return
		}
	}
	var cols []catCol
	var rows []catRow
	var apiErr *apierr.Error
	switch endpoint {
	case "indices":
		cols, rows, apiErr = s.catIndices(r, spec, endpoint)
	case "health":
		cols, rows = s.catHealth(r)
	case "count":
		cols, rows, apiErr = s.catCount(r, spec)
	case "aliases":
		cols, rows = s.catAliases(r, spec)
	case "shards":
		cols, rows, apiErr = s.catShards(r, spec)
	case "nodes":
		if snap := s.clusterSnapshot(); snap.MultiNode && snap.ManagerID == "" && !paramBool(r, "local") {
			writeJSON(w, 503, map[string]any{
				"error": map[string]any{
					"root_cause": []any{map[string]any{"type": "cluster_manager_not_discovered_exception", "reason": nil}},
					"type":       "cluster_manager_not_discovered_exception",
					"reason":     nil,
				},
				"status": 503,
			})
			return
		}
		cols, rows = s.catNodes(r)
	case "cluster_manager", "master":
		cols, rows = s.catClusterManager(r)
	case "nodeattrs":
		cols, rows = s.catNodeAttrs(r)
	case "plugins":
		cols, rows = catPlugins(r)
	case "pending_tasks":
		cols, rows = catPendingTasks(r)
	case "thread_pool":
		cols, rows = catThreadPool(r, spec)
	case "repositories":
		cols, rows = catRepositories(r)
	case "fielddata":
		cols, rows = catFielddata(r)
	case "allocation":
		cols, rows, apiErr = s.catAllocation(r)
	case "recovery":
		cols, rows, apiErr = s.catRecovery(r, spec)
	case "segments":
		cols, rows, apiErr = s.catSegments(r, spec)
	case "tasks":
		cols, rows = s.catTasks(r)
	case "templates":
		cols, rows = s.catTemplates(r, spec)
	}
	if apiErr != nil {
		writeError(w, apiErr)
		return
	}
	if endpoint == "master" {
		w.Header().Set("Warning", `299 OpenSearch-3.9.0-00000000 "[GET /_cat/master] is deprecated! Use [GET /_cat/cluster_manager] instead."`)
	}
	if endpoint == "health" && strings.ToLower(r.URL.Query().Get("ts")) == "false" {
		cols = cols[2:]
	}
	if apiErr := filterCatHealth(r, endpoint, &rows); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	requested := resolveCatColumns(r.URL.Query().Get("h"), cols)
	if apiErr := sortCatRows(r.URL.Query().Get("s"), requested, cols, &rows); apiErr != nil {
		writeError(w, apiErr)
		return
	}
	renderCat(w, r, requested, rows, paramBool(r, "v"))
}

func filterCatHealth(r *http.Request, endpoint string, rows *[]catRow) *apierr.Error {
	if endpoint != "indices" {
		return nil
	}
	health := r.URL.Query().Get("health")
	if health == "" {
		return nil
	}
	if health != "green" && health != "yellow" && health != "red" {
		return &apierr.Error{Type: "illegal_argument_exception", Reason: "unknown cluster health status [" + health + "]", Status: 400}
	}
	out := []catRow{}
	for _, row := range *rows {
		if row.values["health"] == health {
			out = append(out, row)
		}
	}
	*rows = out
	return nil
}

type catRequestedCol struct {
	key     string
	display string
	numeric bool
}

func resolveCatColumns(h string, cols []catCol) []catRequestedCol {
	if h == "" {
		out := make([]catRequestedCol, 0, len(cols))
		for _, c := range cols {
			if c.noDefault {
				continue
			}
			out = append(out, catRequestedCol{key: c.key, display: c.key, numeric: c.numeric})
		}
		return out
	}
	out := []catRequestedCol{}
	for _, token := range strings.Split(h, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		if strings.ContainsAny(token, "*?") {
			for _, c := range cols {
				if wildcard.Match(token, c.key) {
					out = append(out, catRequestedCol{key: c.key, display: c.key, numeric: c.numeric})
				}
			}
			continue
		}
		found := false
		for _, c := range cols {
			if c.key == token {
				out = append(out, catRequestedCol{key: c.key, display: token, numeric: c.numeric})
				found = true
				break
			}
			for _, a := range c.aliases {
				if a == token {
					out = append(out, catRequestedCol{key: c.key, display: token, numeric: c.numeric})
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}
	return out
}

func catAliasToKey(token string, cols []catCol) string {
	for _, c := range cols {
		if c.key == token {
			return token
		}
		for _, a := range c.aliases {
			if a == token {
				return c.key
			}
		}
	}
	return ""
}

func sortCatRows(s string, requested []catRequestedCol, cols []catCol, rows *[]catRow) *apierr.Error {
	if s == "" {
		return nil
	}
	type sortKey struct {
		key  string
		desc bool
	}
	keys := []sortKey{}
	for _, token := range strings.Split(s, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		key := token
		desc := false
		if i := strings.LastIndex(token, ":"); i >= 0 {
			dir := token[i+1:]
			if dir != "asc" && dir != "desc" {
				return &apierr.Error{Type: "unsupported_operation_exception",
					Reason: "Unable to sort by unknown sort key `" + token + "`", Status: 500}
			}
			desc = dir == "desc"
			key = token[:i]
		}
		canonical := catAliasToKey(key, cols)
		if canonical == "" {
			return &apierr.Error{Type: "unsupported_operation_exception",
				Reason: "Unable to sort by unknown sort key `" + token + "`", Status: 500}
		}
		keys = append(keys, sortKey{key: canonical, desc: desc})
	}
	numericCols := map[string]bool{}
	for _, c := range cols {
		numericCols[c.key] = c.numeric
	}
	list := *rows
	sort.SliceStable(list, func(i, j int) bool {
		for _, k := range keys {
			a, b := list[i].values[k.key], list[j].values[k.key]
			if a == nil && b == nil {
				continue
			}
			if a == nil {
				return k.desc
			}
			if b == nil {
				return !k.desc
			}
			var less bool
			if numericCols[k.key] {
				af, aok := jsonv.ToFloat(a)
				bf, bok := jsonv.ToFloat(b)
				if aok && bok {
					less = af < bf
				} else {
					less = fmt.Sprintf("%v", a) < fmt.Sprintf("%v", b)
				}
			} else {
				less = fmt.Sprintf("%v", a) < fmt.Sprintf("%v", b)
			}
			if less {
				return !k.desc
			}
			if fmt.Sprintf("%v", a) != fmt.Sprintf("%v", b) {
				return k.desc
			}
		}
		return false
	})
	*rows = list
	return nil
}

func renderCat(w http.ResponseWriter, r *http.Request, cols []catRequestedCol, rows []catRow, vFlag bool) {
	format := strings.ToLower(r.URL.Query().Get("format"))
	pretty := paramBool(r, "pretty")
	switch format {
	case "json":
		renderCatJSON(w, cols, rows, pretty)
	case "yaml":
		w.Header().Set("Content-Type", "application/yaml")
		renderCatYAML(w, cols, rows)
	default:
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		renderCatText(w, cols, rows, vFlag)
	}
}

func renderCatText(w http.ResponseWriter, cols []catRequestedCol, rows []catRow, vFlag bool) {
	widths := make([]int, len(cols))
	for i, c := range cols {
		if vFlag {
			widths[i] = len(c.display)
		}
	}
	for _, row := range rows {
		for i, c := range cols {
			v := cellString(row.values[c.key])
			if len(v) > widths[i] {
				widths[i] = len(v)
			}
		}
	}
	lines := []string{}
	if vFlag {
		parts := make([]string, len(cols))
		for i, c := range cols {
			if c.numeric {
				parts[i] = padLeft(c.display, widths[i])
			} else {
				parts[i] = padRight(c.display, widths[i])
			}
		}
		lines = append(lines, strings.TrimRight(strings.Join(parts, " "), " "))
	}
	for _, row := range rows {
		parts := make([]string, len(cols))
		for i, c := range cols {
			v := cellString(row.values[c.key])
			if c.numeric {
				parts[i] = padLeft(v, widths[i])
			} else {
				parts[i] = padRight(v, widths[i])
			}
		}
		lines = append(lines, strings.TrimRight(strings.Join(parts, " "), " "))
	}
	if len(lines) == 0 {
		return
	}
	w.Write([]byte(strings.Join(lines, "\n") + "\n"))
}

func padRight(s string, n int) string {
	for len(s) < n {
		s += " "
	}
	return s
}

func padLeft(s string, n int) string {
	for len(s) < n {
		s = " " + s
	}
	return s
}

func cellString(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

func renderCatJSON(w http.ResponseWriter, cols []catRequestedCol, rows []catRow, pretty bool) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	var buf bytes.Buffer
	writeCatJSON(&buf, cols, rows, pretty)
	cw, ok := w.(*captureWriter)
	if ok {
		cw.ordered = true
	}
	w.WriteHeader(200)
	w.Write(buf.Bytes())
}

func writeCatJSON(buf *bytes.Buffer, cols []catRequestedCol, rows []catRow, pretty bool) {
	if pretty {
		buf.WriteString("[\n")
		for ri, row := range rows {
			buf.WriteString("  ")
			writeCatJSONObject(buf, cols, row, 1, true)
			if ri < len(rows)-1 {
				buf.WriteString(",")
			}
			buf.WriteString("\n")
		}
		buf.WriteString("]\n")
		return
	}
	buf.WriteString("[")
	for ri, row := range rows {
		if ri > 0 {
			buf.WriteString(",")
		}
		writeCatJSONObject(buf, cols, row, 0, false)
	}
	buf.WriteString("]")
}

func writeCatJSONObject(buf *bytes.Buffer, cols []catRequestedCol, row catRow, indent int, pretty bool) {
	buf.WriteString("{")
	for i, c := range cols {
		if i > 0 {
			buf.WriteString(",")
		}
		if pretty {
			buf.WriteString("\n")
			for j := 0; j < indent+1; j++ {
				buf.WriteString("  ")
			}
		}
		buf.WriteString(jsonv.EncodeString(c.display))
		if pretty {
			buf.WriteString(" : ")
		} else {
			buf.WriteString(":")
		}
		v := row.values[c.key]
		if v == nil {
			buf.WriteString("null")
		} else {
			buf.WriteString(jsonv.EncodeString(fmt.Sprintf("%v", v)))
		}
	}
	if pretty && len(cols) > 0 {
		buf.WriteString("\n")
		for j := 0; j < indent; j++ {
			buf.WriteString("  ")
		}
	}
	buf.WriteString("}")
}

func renderCatYAML(w http.ResponseWriter, cols []catRequestedCol, rows []catRow) {
	var buf bytes.Buffer
	buf.WriteString("---\n")
	for _, row := range rows {
		for i, c := range cols {
			prefix := "  "
			if i == 0 {
				prefix = "- "
			}
			buf.WriteString(prefix + c.display + ": ")
			v := row.values[c.key]
			if v == nil {
				buf.WriteString("null")
			} else {
				buf.WriteString(jsonv.EncodeString(fmt.Sprintf("%v", v)))
			}
			buf.WriteString("\n")
		}
	}
	w.Write(buf.Bytes())
}

// ------------------------------------------------------------------- help

func (s *Server) writeCatHelp(w http.ResponseWriter, r *http.Request, endpoint string) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	var cols []catCol
	switch endpoint {
	case "indices":
		all := catIndicesColumns()
		cols = append(append([]catCol{}, all[:8]...), all[10], all[11], all[8], all[9])
	case "health":
		cols = catHealthColumns()
	case "aliases":
		cols = catAliasesColumns()
	case "shards":
		cols = catShardsColumns()
	case "recovery":
		cols = catRecoveryColumns()
	default:
		cols = []catCol{{key: "help", aliases: []string{}, desc: endpoint + " help"}}
	}
	var buf bytes.Buffer
	for _, c := range cols {
		alias := strings.Join(c.aliases, ",")
		if alias == "" {
			alias = c.key
		}
		buf.WriteString(padRight(c.key, 22) + " | " + padRight(alias, 22) + " | " + c.desc + "\n")
	}
	w.Write(buf.Bytes())
}

// ---------------------------------------------------------------- indices

func catIndicesColumns() []catCol {
	return []catCol{
		{key: "health", aliases: []string{"h"}, desc: "current health status"},
		{key: "status", aliases: []string{"s"}, desc: "open/close status"},
		{key: "index", aliases: []string{"i", "idx"}, desc: "index name"},
		{key: "uuid", aliases: []string{"id"}, desc: "index uuid"},
		{key: "pri", aliases: []string{"p", "shardsPrimary"}, desc: "number of primary shards", numeric: true},
		{key: "rep", aliases: []string{"r", "shardsReplica"}, desc: "number of replica shards", numeric: true},
		{key: "docs.count", aliases: []string{"dc", "docsCount"}, desc: "available docs", numeric: true},
		{key: "docs.deleted", aliases: []string{"dd", "docsDeleted"}, desc: "deleted docs", numeric: true},
		{key: "store.size", aliases: []string{"ss", "storeSize"}, desc: "store size of primaries & replicas", numeric: true},
		{key: "pri.store.size", aliases: []string{"pss", "priStoreSize"}, desc: "store size of primaries", numeric: true},
		{key: "creation.date", aliases: []string{"cd"}, desc: "creation date", numeric: true, noDefault: true},
		{key: "creation.date.string", aliases: []string{"cds"}, desc: "creation date string", noDefault: true},
	}
}

func (s *Server) catIndices(r *http.Request, spec, endpoint string) ([]catCol, []catRow, *apierr.Error) {
	defer s.lockAllIndicesRead()()
	all := catIndicesColumns()
	expandRaw := r.URL.Query().Get("expand_wildcards")
	expand := map[string]bool{"open": true, "closed": true}
	if expandRaw != "" {
		parsed, apiErr := parseExpandWildcards(expandRaw, nil)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		expand = parsed
		expand["closed"] = parsed["closed"]
	}
	o := specOpts{expand: expand}
	o.ignoreUnavailable = paramBool(r, "ignore_unavailable")
	indices, apiErr := s.resolveSpec(spec, o)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	rows := []catRow{}
	for _, idx := range indices {
		h := s.computeIndexHealthAlloc(idx)
		row := catRow{values: map[string]any{}}
		row.values["health"] = h.Status
		status := "open"
		if idx.Closed {
			status = "close"
		}
		row.values["status"] = status
		row.values["index"] = idx.Name
		row.values["uuid"] = idx.UUID
		row.values["pri"] = strconv.Itoa(h.NumShards)
		row.values["rep"] = strconv.Itoa(h.NumReplicas)
		if idx.Closed {
			row.values["docs.count"] = nil
			row.values["docs.deleted"] = nil
			row.values["store.size"] = nil
			row.values["pri.store.size"] = nil
		} else {
			row.values["docs.count"] = strconv.Itoa(mapping.IndexDocCount(idx))
			row.values["docs.deleted"] = "0"
			row.values["store.size"] = formatCatBytes(storeBytes(idx), r.URL.Query().Get("bytes"))
			row.values["pri.store.size"] = formatCatBytes(storeBytes(idx), r.URL.Query().Get("bytes"))
		}
		row.values["creation.date"] = strconv.FormatInt(idx.CreationDate, 10)
		row.values["creation.date.string"] = time.UnixMilli(idx.CreationDate).UTC().Format("2006-01-02T15:04:05.000Z")
		rows = append(rows, row)
	}
	if _, ok := r.URL.Query()["h"]; !ok {
		sort.SliceStable(rows, func(i, j int) bool {
			return fmt.Sprintf("%v", rows[i].values["index"]) < fmt.Sprintf("%v", rows[j].values["index"])
		})
	}
	return all, rows, nil
}

func storeBytes(idx *model.Index) int64 {
	if len(idx.Docs) == 0 {
		return 0
	}
	return int64(len(idx.Docs))*64 + 64
}

func formatCatBytes(n int64, unit string) string {
	switch unit {
	case "b":
		return strconv.FormatInt(n, 10)
	case "kb":
		return strconv.FormatInt(n/1024, 10)
	case "mb":
		return strconv.FormatInt(n/(1024*1024), 10)
	case "gb":
		return strconv.FormatInt(n/(1024*1024*1024), 10)
	}
	if n < 1024 {
		return strconv.FormatInt(n, 10) + "b"
	}
	if n < 1024*1024 {
		return trimFloat(float64(n)/1024) + "kb"
	}
	if n < 1024*1024*1024 {
		return trimFloat(float64(n)/(1024*1024)) + "mb"
	}
	return trimFloat(float64(n)/(1024*1024*1024)) + "gb"
}

// catTimeUnits are the units a cat time parameter takes; another value leaves
// the default formatting.
var catTimeUnits = map[string]time.Duration{
	"nanos": time.Nanosecond, "micros": time.Microsecond, "ms": time.Millisecond,
	"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour,
}

// formatCatTime formats a cat time value as OpenSearch does: a whole number in
// the time parameter's unit, or else in the largest unit it has one of ("0s"
// when zero).
func formatCatTime(d time.Duration, unit string) string {
	if u, ok := catTimeUnits[unit]; ok {
		return strconv.FormatInt(int64(d/u), 10)
	}
	if d == 0 {
		return "0s"
	}
	for _, name := range []string{"d", "h", "m", "s", "ms", "micros"} {
		if u := catTimeUnits[name]; d >= u {
			return trimFloat(float64(d)/float64(u)) + name
		}
	}
	return strconv.FormatInt(int64(d), 10) + "nanos"
}

func trimFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	return s
}

// ----------------------------------------------------------------- health

func catHealthColumns() []catCol {
	return []catCol{
		{key: "epoch", aliases: []string{"e"}, desc: "seconds since 1970", numeric: true},
		{key: "timestamp", aliases: []string{"ts"}, desc: "time of day"},
		{key: "cluster", aliases: []string{"cl"}, desc: "cluster name"},
		{key: "status", aliases: []string{"st"}, desc: "health status"},
		{key: "node.total", aliases: []string{"nt"}, desc: "total number of nodes", numeric: true},
		{key: "node.data", aliases: []string{"nd"}, desc: "number of data nodes", numeric: true},
		{key: "discovered_cluster_manager", aliases: []string{"dcm"}, desc: "cluster manager node discovered"},
		{key: "shards", aliases: []string{"t", "sh", "total"}, desc: "total number of shards", numeric: true},
		{key: "pri", aliases: []string{"p"}, desc: "number of primary shards", numeric: true},
		{key: "relo", aliases: []string{"r"}, desc: "number of relocating nodes", numeric: true},
		{key: "init", aliases: []string{"i"}, desc: "number of initializing nodes", numeric: true},
		{key: "unassign", aliases: []string{"u"}, desc: "number of unassigned shards", numeric: true},
		{key: "pending_tasks", aliases: []string{"pt"}, desc: "number of pending tasks", numeric: true},
		{key: "max_task_wait_time", aliases: []string{"mtwt"}, desc: "max time of longest tasks"},
		{key: "active_shards_percent", aliases: []string{"asp"}, desc: "percent of active shards"},
	}
}

func (s *Server) catHealth(r *http.Request) ([]catCol, []catRow) {
	defer s.lockAllIndicesRead()()
	indices, _ := s.resolveIndices("*", resolveOpts{wildcardClosed: true})
	status := "green"
	pri, active, unassigned := 0, 0, 0
	snap := s.clusterSnapshot()
	for _, idx := range indices {
		h := s.computeIndexHealthAlloc(idx)
		status = worstStatus(status, h.Status)
		pri += h.ActivePrimary
		active += h.Active
		unassigned += h.Unassigned
	}
	total := active + unassigned
	pct := 100.0
	if total > 0 {
		pct = float64(active) / float64(total) * 100
	}
	now := time.Now()
	row := catRow{values: map[string]any{}}
	row.values["epoch"] = strconv.FormatInt(now.Unix(), 10)
	row.values["timestamp"] = now.Format("15:04:05")
	row.values["cluster"] = snap.ClusterName
	row.values["status"] = status
	row.values["node.total"] = strconv.Itoa(len(snap.Nodes))
	row.values["node.data"] = strconv.Itoa(snap.DataNodeCount())
	row.values["discovered_cluster_manager"] = strconv.FormatBool(snap.ManagerID != "")
	row.values["shards"] = strconv.Itoa(total)
	row.values["pri"] = strconv.Itoa(pri)
	row.values["relo"] = "0"
	row.values["init"] = "0"
	row.values["unassign"] = strconv.Itoa(unassigned)
	row.values["pending_tasks"] = "0"
	row.values["max_task_wait_time"] = "-"
	row.values["active_shards_percent"] = strconv.FormatFloat(pct, 'f', 1, 64) + "%"
	return catHealthColumns(), []catRow{row}
}

// ------------------------------------------------------------------ count

func (s *Server) catCount(r *http.Request, spec string) ([]catCol, []catRow, *apierr.Error) {
	cols := []catCol{
		{key: "epoch", aliases: []string{"e"}, desc: "seconds since 1970", numeric: true},
		{key: "timestamp", aliases: []string{"ts"}, desc: "time of day"},
		{key: "count", aliases: []string{"c"}, desc: "document count", numeric: true},
	}
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(spec, resolveOpts{missing404: true, namedClosed: true})
	if apiErr != nil {
		return nil, nil, apiErr
	}
	count := 0
	for _, idx := range indices {
		if idx.Closed {
			return nil, nil, &apierr.Error{Type: "index_closed_exception", Reason: "closed", Status: 400}
		}
	}
	for _, idx := range indices {
		count += len(idx.Docs)
	}
	if spec != "" && !strings.ContainsAny(spec, "*?") {
		for _, idx := range indices {
			for aliasName, def := range idx.Aliases {
				if aliasName == spec {
					filtered := 0
					for id := range idx.Docs {
						doc, _ := idx.DocSource(id)
						if matchesAliasFilter(doc, def) {
							filtered++
						}
					}
					if len(def) > 0 {
						count = filtered
					}
				}
			}
		}
	}
	now := time.Now()
	row := catRow{values: map[string]any{
		"epoch":     strconv.FormatInt(now.Unix(), 10),
		"timestamp": now.Format("15:04:05"),
		"count":     strconv.Itoa(count),
	}}
	return cols, []catRow{row}, nil
}

func matchesAliasFilter(doc map[string]any, def map[string]any) bool {
	filter, ok := def["filter"].(map[string]any)
	if !ok {
		return true
	}
	term, ok := filter["term"].(map[string]any)
	if !ok {
		return true
	}
	for field, want := range term {
		got, ok := doc[field]
		if !ok {
			return false
		}
		if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", want) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- aliases

func catAliasesColumns() []catCol {
	return []catCol{
		{key: "alias", aliases: []string{"a"}, desc: "alias name"},
		{key: "index", aliases: []string{"i", "idx"}, desc: "index alias points to"},
		{key: "filter", aliases: []string{"f", "fi"}, desc: "filter"},
		{key: "routing.index", aliases: []string{"ri", "routingIndex"}, desc: "index routing"},
		{key: "routing.search", aliases: []string{"rs", "routingSearch"}, desc: "search routing"},
		{key: "is_write_index", aliases: []string{"w", "isWriteIndex"}, desc: "write index"},
	}
}

func (s *Server) catAliases(r *http.Request, spec string) ([]catCol, []catRow) {
	defer s.lockAllIndicesRead()()
	rows := []catRow{}
	if spec == "" {
		spec = "*"
	}
	for _, idx := range s.Indices {
		for alias, def := range idx.Aliases {
			if !wildcard.Match(spec, alias) {
				continue
			}
			row := catRow{values: map[string]any{}}
			row.values["alias"] = alias
			row.values["index"] = idx.Name
			if _, ok := def["filter"]; ok {
				row.values["filter"] = "*"
			} else {
				row.values["filter"] = "-"
			}
			if v, ok := def["index_routing"]; ok {
				row.values["routing.index"] = fmt.Sprintf("%v", v)
			} else {
				row.values["routing.index"] = "-"
			}
			if v, ok := def["search_routing"]; ok {
				row.values["routing.search"] = fmt.Sprintf("%v", v)
			} else {
				row.values["routing.search"] = "-"
			}
			if v, ok := def["is_write_index"]; ok {
				row.values["is_write_index"] = fmt.Sprintf("%v", v)
			} else {
				row.values["is_write_index"] = "-"
			}
			rows = append(rows, row)
		}
	}
	return catAliasesColumns(), rows
}

// ----------------------------------------------------------------- shards

func catShardsColumns() []catCol {
	return []catCol{
		{key: "index", aliases: []string{"i", "idx"}, desc: "index name"},
		{key: "shard", aliases: []string{"s", "sh"}, desc: "shard name", numeric: true},
		{key: "prirep", aliases: []string{"p", "pr", "primaryOrReplica"}, desc: "primary or replica"},
		{key: "state", aliases: []string{"st"}, desc: "shard state"},
		{key: "docs", aliases: []string{"d", "dc", "docsCount"}, desc: "number of docs in shard", numeric: true},
		{key: "store", aliases: []string{"sto", "storeSize"}, desc: "store size of shard", numeric: true},
		{key: "ip", aliases: []string{"p", "publishAddress"}, desc: "ip of node"},
		{key: "node", aliases: []string{"n", "nodeName"}, desc: "name of node"},
		{key: "unassigned.reason", aliases: []string{"ur"}, desc: "unassigned reason", noDefault: true},
	}
}

func (s *Server) catShards(r *http.Request, spec string) ([]catCol, []catRow, *apierr.Error) {
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(spec, resolveOpts{missing404: !paramBool(r, "ignore_unavailable")})
	if apiErr != nil {
		return nil, nil, apiErr
	}
	for _, idx := range indices {
		if idx.Closed {
			return nil, nil, &apierr.Error{Type: "index_closed_exception", Reason: "closed (" + idx.Name + ")", Status: 400}
		}
	}
	rows := []catRow{}
	for _, idx := range indices {
		perShard := docsPerShard(idx)
		alloc := s.indexAllocation(idx)
		for i := 0; i < idx.NumShards(); i++ {
			for _, c := range alloc.Shards[i] {
				row := catRow{values: map[string]any{}}
				row.values["index"] = idx.Name
				row.values["shard"] = strconv.Itoa(i)
				if c.Primary {
					row.values["prirep"] = "p"
				} else {
					row.values["prirep"] = "r"
				}
				row.values["state"] = c.State
				if c.State == "STARTED" {
					row.values["docs"] = strconv.Itoa(perShard[i])
					row.values["store"] = formatCatBytes(int64(perShard[i])*64, r.URL.Query().Get("bytes"))
					row.values["ip"] = nodeHost
					row.values["node"] = c.NodeName
					row.values["unassigned.reason"] = nil
				} else {
					row.values["docs"] = nil
					row.values["store"] = nil
					row.values["ip"] = nil
					row.values["node"] = nil
					reason := c.UnassignedReason
					if reason == "" {
						reason = "INDEX_CREATED"
					}
					row.values["unassigned.reason"] = reason
				}
				rows = append(rows, row)
			}
		}
	}
	if _, ok := r.URL.Query()["s"]; !ok {
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].values["index"] != rows[j].values["index"] {
				return fmt.Sprintf("%v", rows[i].values["index"]) < fmt.Sprintf("%v", rows[j].values["index"])
			}
			if rows[i].values["shard"] != rows[j].values["shard"] {
				return fmt.Sprintf("%v", rows[i].values["shard"]) < fmt.Sprintf("%v", rows[j].values["shard"])
			}
			return rows[i].values["prirep"] == "p"
		})
	}
	return catShardsColumns(), rows, nil
}

// docsPerShard counts the documents of each shard of idx.
func docsPerShard(idx *model.Index) []int {
	out := make([]int, idx.NumShards())
	for id := range idx.Docs {
		if sh := idx.DocShard(id); sh < len(out) {
			out[sh]++
		}
	}
	return out
}

// ------------------------------------------------------------------ nodes

func catNodesColumns() []catCol {
	return []catCol{
		{key: "ip", aliases: []string{"i"}, desc: "ip address", numeric: true},
		{key: "heap.percent", aliases: []string{"hp", "heapPercent"}, desc: "heap percent", numeric: true},
		{key: "ram.percent", aliases: []string{"rp", "ramPercent"}, desc: "ram percent", numeric: true},
		{key: "cpu", aliases: []string{"c"}, desc: "cpu", numeric: true},
		{key: "load_1m", aliases: []string{"l"}, desc: "load 1m", numeric: true},
		{key: "load_5m", aliases: []string{"l"}, desc: "load 5m", numeric: true},
		{key: "load_15m", aliases: []string{"l"}, desc: "load 15m", numeric: true},
		{key: "node.role", aliases: []string{"r", "role", "nodeRole"}, desc: "node role"},
		{key: "node.roles", aliases: []string{"r", "roles", "nodeRoles"}, desc: "node roles"},
		{key: "cluster_manager", aliases: []string{"m", "clusterManager"}, desc: "cluster manager node"},
		{key: "master", aliases: []string{"m", "master"}, desc: "master node", noDefault: true},
		{key: "name", aliases: []string{"n"}, desc: "node name"},
		{key: "id", aliases: []string{"id"}, desc: "node id", noDefault: true},
		{key: "version", aliases: []string{"v"}, desc: "node version", noDefault: true},
	}
}

func (s *Server) catNodes(r *http.Request) ([]catCol, []catRow) {
	fullID := paramBool(r, "full_id")
	snap := s.clusterSnapshot()
	rows := make([]catRow, 0, len(snap.Nodes))
	for _, n := range snap.Nodes {
		row := catRow{values: map[string]any{}}
		row.values["ip"] = nodeHost
		row.values["heap.percent"] = "12"
		row.values["ram.percent"] = "40"
		row.values["cpu"] = "5"
		row.values["load_1m"] = "0.50"
		row.values["load_5m"] = "0.40"
		row.values["load_15m"] = "0.30"
		row.values["node.role"] = n.RoleLetters()
		row.values["node.roles"] = strings.Join(n.Roles, ",")
		cm := "-"
		if n.ID == snap.ManagerID {
			cm = "*"
		}
		row.values["cluster_manager"] = cm
		row.values["master"] = cm
		row.values["name"] = n.Name
		id := n.ID
		if !fullID && len(id) > 4 {
			id = id[:4]
		}
		row.values["id"] = id
		row.values["version"] = model.NodeVersion
		rows = append(rows, row)
	}
	return catNodesColumns(), rows
}

func (s *Server) catClusterManager(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "id", aliases: []string{"nodeId"}, desc: "node id"},
		{key: "host", aliases: []string{"h"}, desc: "host name"},
		{key: "ip", aliases: []string{"i"}, desc: "ip address"},
		{key: "node", aliases: []string{"n"}, desc: "node name"},
	}
	snap := s.clusterSnapshot()
	if mgr, ok := snap.NodeByID(snap.ManagerID); ok {
		return cols, []catRow{{values: map[string]any{
			"id": mgr.ID, "host": nodeHost, "ip": nodeHost, "node": mgr.Name,
		}}}
	}
	return cols, nil
}

func (s *Server) catNodeAttrs(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "node", aliases: []string{"n"}, desc: "node name"},
		{key: "host", aliases: []string{"h"}, desc: "host name"},
		{key: "ip", aliases: []string{"i"}, desc: "ip address"},
		{key: "attr", aliases: []string{"a"}, desc: "attribute name"},
		{key: "value", aliases: []string{"v"}, desc: "attribute value"},
	}
	snap := s.clusterSnapshot()
	rows := []catRow{}
	for _, n := range snap.Nodes {
		rows = append(rows, catRow{values: map[string]any{
			"node": n.Name, "host": nodeHost, "ip": nodeHost,
			"attr": "shard_indexing_pressure_enabled", "value": "true",
		}})
		keys := make([]string, 0, len(n.Attrs))
		for k := range n.Attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rows = append(rows, catRow{values: map[string]any{
				"node": n.Name, "host": nodeHost, "ip": nodeHost,
				"attr": k, "value": n.Attrs[k],
			}})
		}
	}
	return cols, rows
}

func catPlugins(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "name", aliases: []string{"n"}, desc: "node name"},
		{key: "component", aliases: []string{"c"}, desc: "component"},
		{key: "version", aliases: []string{"v"}, desc: "version"},
	}
	rows := make([]catRow, 0, len(pluginNames))
	for _, name := range pluginNames {
		rows = append(rows, catRow{values: map[string]any{
			"name": model.NodeName, "component": name, "version": pluginVersion,
		}})
	}
	return cols, rows
}

func catPendingTasks(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "insertOrder", aliases: []string{"o"}, desc: "insert order", numeric: true},
		{key: "timeInQueue", aliases: []string{"t"}, desc: "time in queue"},
		{key: "priority", aliases: []string{"p"}, desc: "priority"},
		{key: "source", aliases: []string{"s"}, desc: "source"},
	}
	return cols, nil
}

func catThreadPool(r *http.Request, spec string) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "node_name", aliases: []string{"nn"}, desc: "node name"},
		{key: "name", aliases: []string{"n"}, desc: "thread pool name"},
		{key: "active", aliases: []string{"a"}, desc: "active threads", numeric: true},
		{key: "queue", aliases: []string{"q"}, desc: "queue size", numeric: true},
		{key: "rejected", aliases: []string{"r"}, desc: "rejected threads", numeric: true},
		{key: "type", aliases: []string{"t"}, desc: "pool type", noDefault: true},
		{key: "queue_size", aliases: []string{"qs"}, desc: "queue size limit", numeric: true, noDefault: true},
	}
	pools := nodeThreadPools()
	rows := []catRow{}
	for _, name := range sortedThreadPoolNames() {
		if spec != "" {
			matched := false
			for _, pat := range strings.Split(spec, ",") {
				if wildcard.Match(pat, name) {
					matched = true
				}
			}
			if !matched {
				continue
			}
		}
		pool, _ := pools[name].(map[string]any)
		row := catRow{values: map[string]any{
			"node_name": model.NodeName,
			"name":      name,
			"active":    "0",
			"queue":     "0",
			"rejected":  "0",
		}}
		if pool != nil {
			row.values["type"] = fmt.Sprintf("%v", pool["type"])
			row.values["queue_size"] = fmt.Sprintf("%v", pool["queue_size"])
		}
		rows = append(rows, row)
	}
	return cols, rows
}

func catRepositories(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "id", aliases: []string{"i"}, desc: "repository id"},
		{key: "type", aliases: []string{"t"}, desc: "repository type"},
	}
	return cols, nil
}

func catFielddata(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "id", aliases: []string{"i"}, desc: "node id"},
		{key: "host", aliases: []string{"h"}, desc: "host name"},
		{key: "ip", aliases: []string{"ip"}, desc: "ip address"},
		{key: "node", aliases: []string{"n"}, desc: "node name"},
		{key: "field", aliases: []string{"f"}, desc: "field name"},
		{key: "size", aliases: []string{"s"}, desc: "field size", numeric: true},
	}
	return cols, nil
}

func (s *Server) catAllocation(r *http.Request) ([]catCol, []catRow, *apierr.Error) {
	cols := []catCol{
		{key: "shards", aliases: []string{"s"}, desc: "number of shards", numeric: true},
		{key: "disk.indices", aliases: []string{"di"}, desc: "disk used by indices", numeric: true},
		{key: "disk.used", aliases: []string{"du"}, desc: "disk used", numeric: true},
		{key: "disk.avail", aliases: []string{"da"}, desc: "disk available", numeric: true},
		{key: "disk.total", aliases: []string{"dt"}, desc: "disk total", numeric: true},
		{key: "disk.percent", aliases: []string{"dp"}, desc: "disk percent", numeric: true},
		{key: "host", aliases: []string{"h"}, desc: "host name"},
		{key: "ip", aliases: []string{"ip"}, desc: "ip address"},
		{key: "node", aliases: []string{"n"}, desc: "node name"},
	}
	defer s.lockAllIndicesRead()()
	indices, _ := s.resolveIndices("*", resolveOpts{wildcardClosed: true})
	shards, assignedBytes, unassigned := 0, int64(0), 0
	for _, idx := range indices {
		if idx.Closed {
			continue
		}
		h := computeIndexHealth(idx, s.clusterSnapshot().DataNodeCount())
		shards += h.Active
		unassigned += h.Unassigned
		assignedBytes += storeBytes(idx)
	}
	bytesParam := r.URL.Query().Get("bytes")
	var unusedAPIErr *apierr.Error
	_ = unusedAPIErr
	diskTotal := int64(500107862016)
	row := catRow{values: map[string]any{
		"shards":       strconv.Itoa(shards),
		"disk.indices": formatCatBytes(assignedBytes, bytesParam),
		"disk.used":    formatCatBytes(int64(1024*1024*1024), bytesParam),
		"disk.avail":   formatCatBytes(diskTotal-int64(1024*1024*1024), bytesParam),
		"disk.total":   formatCatBytes(diskTotal, bytesParam),
		"disk.percent": "1",
		"host":         nodeHost,
		"ip":           nodeHost,
		"node":         model.NodeName,
	}}
	rows := []catRow{row}
	if unassigned > 0 {
		un := catRow{values: map[string]any{
			"shards":       strconv.Itoa(unassigned),
			"disk.indices": nil,
			"disk.used":    nil,
			"disk.avail":   nil,
			"disk.total":   nil,
			"disk.percent": nil,
			"host":         nil,
			"ip":           nil,
			"node":         "UNASSIGNED",
		}}
		rows = append(rows, un)
	}
	return cols, rows, nil
}

func catRecoveryColumns() []catCol {
	return []catCol{
		{key: "index", aliases: []string{"i", "idx"}, desc: "index name"},
		{key: "shard", aliases: []string{"s", "sh"}, desc: "shard name", numeric: true},
		{key: "start_time", aliases: []string{"start"}, desc: "recovery start time", noDefault: true},
		{key: "start_time_millis", aliases: []string{"start_millis"}, desc: "recovery start time in epoch milliseconds", noDefault: true},
		{key: "stop_time", aliases: []string{"stop"}, desc: "recovery stop time", noDefault: true},
		{key: "stop_time_millis", aliases: []string{"stop_millis"}, desc: "recovery stop time in epoch milliseconds", noDefault: true},
		{key: "time", aliases: []string{"t", "ti"}, desc: "recovery time"},
		{key: "type", aliases: []string{"ty"}, desc: "recovery type"},
		{key: "stage", aliases: []string{"st"}, desc: "recovery stage"},
		{key: "source_host", aliases: []string{"shost"}, desc: "source host"},
		{key: "source_node", aliases: []string{"snode"}, desc: "source node name"},
		{key: "target_host", aliases: []string{"thost"}, desc: "target host"},
		{key: "target_node", aliases: []string{"tnode"}, desc: "target node name"},
		{key: "repository", aliases: []string{"rep"}, desc: "repository"},
		{key: "snapshot", aliases: []string{"snap"}, desc: "snapshot"},
		{key: "files", aliases: []string{"f"}, desc: "number of files to recover", numeric: true},
		{key: "files_recovered", aliases: []string{"fr"}, desc: "files recovered", numeric: true},
		{key: "files_percent", aliases: []string{"fp"}, desc: "percent of files recovered"},
		{key: "files_total", aliases: []string{"tf"}, desc: "total number of files", numeric: true},
		{key: "bytes", aliases: []string{"b"}, desc: "number of bytes to recover", numeric: true},
		{key: "bytes_recovered", aliases: []string{"br"}, desc: "bytes recovered", numeric: true},
		{key: "bytes_percent", aliases: []string{"bp"}, desc: "percent of bytes recovered"},
		{key: "bytes_total", aliases: []string{"tb"}, desc: "total number of bytes", numeric: true},
		{key: "translog_ops", aliases: []string{"to"}, desc: "number of translog ops to recover", numeric: true},
		{key: "translog_ops_recovered", aliases: []string{"tor"}, desc: "translog ops recovered", numeric: true},
		{key: "translog_ops_percent", aliases: []string{"top"}, desc: "percent of translog ops recovered"},
	}
}

func (s *Server) catRecovery(r *http.Request, spec string) ([]catCol, []catRow, *apierr.Error) {
	cols := catRecoveryColumns()
	if err := strictBoolParam(r, "active_only"); err != nil {
		return nil, nil, err
	}
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(spec, resolveOpts{missing404: true})
	if apiErr != nil {
		return nil, nil, apiErr
	}
	rows := []catRow{}
	// every shard recovered from an empty store when its index was created:
	// none is still recovering
	if paramBool(r, "active_only") {
		return cols, rows, nil
	}
	bytes := formatCatBytes(0, r.URL.Query().Get("bytes"))
	for _, idx := range indices {
		if idx.Closed {
			continue
		}
		created := dates.FormatEpochMillis(idx.CreationDate)
		millis := strconv.FormatInt(idx.CreationDate, 10)
		for i := 0; i < idx.NumShards(); i++ {
			row := catRow{values: map[string]any{
				"index": idx.Name, "shard": strconv.Itoa(i),
				"start_time": created, "start_time_millis": millis,
				"stop_time": created, "stop_time_millis": millis, "time": formatCatTime(0, r.URL.Query().Get("time")),
				"type": "empty_store", "stage": "done",
				"source_host": "n/a", "source_node": "n/a",
				"target_host": nodeHost, "target_node": model.NodeName,
				"repository": "n/a", "snapshot": "n/a",
				"files": "0", "files_recovered": "0", "files_percent": "0.0%", "files_total": "0",
				"bytes": bytes, "bytes_recovered": bytes, "bytes_percent": "0.0%", "bytes_total": bytes,
				"translog_ops": "0", "translog_ops_recovered": "0", "translog_ops_percent": "100.0%",
			}}
			rows = append(rows, row)
		}
	}
	return cols, rows, nil
}

func (s *Server) catSegments(r *http.Request, spec string) ([]catCol, []catRow, *apierr.Error) {
	cols := []catCol{
		{key: "index", aliases: []string{"i", "idx"}, desc: "index name"},
		{key: "shard", aliases: []string{"s", "sh"}, desc: "shard name", numeric: true},
		{key: "prirep", aliases: []string{"p", "pr", "primaryOrReplica"}, desc: "primary or replica"},
		{key: "ip", aliases: []string{"ip"}, desc: "ip address"},
		{key: "segment", aliases: []string{"seg"}, desc: "segment name"},
		{key: "generation", aliases: []string{"g", "gen"}, desc: "segment generation", numeric: true},
		{key: "docs.count", aliases: []string{"dc", "docsCount"}, desc: "number of docs", numeric: true},
		{key: "docs.deleted", aliases: []string{"dd", "docsDeleted"}, desc: "deleted docs", numeric: true},
		{key: "size", aliases: []string{"si"}, desc: "segment size", numeric: true},
		{key: "size.memory", aliases: []string{"sm"}, desc: "segment memory", numeric: true},
		{key: "committed", aliases: []string{"ic", "isCommitted"}, desc: "committed"},
		{key: "searchable", aliases: []string{"is", "isSearchable"}, desc: "searchable"},
		{key: "version", aliases: []string{"v"}, desc: "version"},
		{key: "compound", aliases: []string{"c"}, desc: "compound"},
	}
	defer s.lockAllIndicesRead()()
	indices, apiErr := s.resolveIndices(spec, resolveOpts{missing404: true})
	if apiErr != nil {
		return nil, nil, apiErr
	}
	rows := []catRow{}
	for _, idx := range indices {
		if idx.Closed {
			continue
		}
		perShard := docsPerShard(idx)
		for i := 0; i < idx.NumShards(); i++ {
			if perShard[i] == 0 {
				continue
			}
			row := catRow{values: map[string]any{
				"index": idx.Name, "shard": strconv.Itoa(i), "prirep": "p", "ip": nodeHost,
				"segment": fmt.Sprintf("_%d", i), "generation": "0",
				"docs.count": strconv.Itoa(perShard[i]), "docs.deleted": "0",
				"size":        formatCatBytes(int64(perShard[i])*64, r.URL.Query().Get("bytes")),
				"size.memory": "0b", "committed": "true", "searchable": "true",
				"version": luceneVersion, "compound": "true",
			}}
			rows = append(rows, row)
		}
	}
	return cols, rows, nil
}

func (s *Server) catTasks(r *http.Request) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "action", aliases: []string{"ac"}, desc: "action"},
		{key: "task_id", aliases: []string{"ti"}, desc: "task id"},
		{key: "parent_task_id", aliases: []string{"pti"}, desc: "parent task id"},
		{key: "type", aliases: []string{"ty"}, desc: "task type"},
		{key: "start_time", aliases: []string{"st"}, desc: "start time"},
		{key: "timestamp", aliases: []string{"ts"}, desc: "timestamp"},
		{key: "running_time", aliases: []string{"rt"}, desc: "running time"},
		{key: "ip", aliases: []string{"i"}, desc: "ip"},
		{key: "node", aliases: []string{"n"}, desc: "node name"},
	}
	rows := []catRow{}
	for _, t := range s.syntheticTasks() {
		if !taskActionMatches(t, r.URL.Query().Get("actions")) {
			continue
		}
		row := catRow{values: map[string]any{
			"action":       t["action"],
			"task_id":      fmt.Sprintf("%v:%v", t["node"], t["id"]),
			"type":         t["type"],
			"start_time":   time.UnixMilli(nowMillis()).UTC().Format("15:04:05"),
			"timestamp":    strconv.FormatInt(nowMillis(), 10),
			"running_time": formatCatTime(time.Millisecond, r.URL.Query().Get("time")),
			"ip":           nodeHost,
			"node":         model.NodeName,
		}}
		if pid, ok := t["parent_task_id"]; ok {
			row.values["parent_task_id"] = pid
		} else {
			row.values["parent_task_id"] = nil
		}
		rows = append(rows, row)
	}
	return cols, rows
}

func (s *Server) catTemplates(r *http.Request, spec string) ([]catCol, []catRow) {
	cols := []catCol{
		{key: "name", aliases: []string{"n"}, desc: "template name"},
		{key: "index_patterns", aliases: []string{"ip"}, desc: "index patterns"},
		{key: "order", aliases: []string{"o"}, desc: "order", numeric: true},
		{key: "version", aliases: []string{"v"}, desc: "version", numeric: true},
		{key: "composed_of", aliases: []string{"co"}, desc: "composed of"},
	}
	defer s.lockAllIndicesRead()()
	rows := []catRow{}
	match := func(name string) bool {
		if spec == "" || spec == "*" {
			return true
		}
		for _, pat := range strings.Split(spec, ",") {
			if wildcard.Match(pat, name) {
				return true
			}
		}
		return false
	}
	for name, tpl := range s.LegacyTemplates {
		if !match(name) {
			continue
		}
		patterns := tpl["index_patterns"]
		row := catRow{values: map[string]any{
			"name":           name,
			"index_patterns": formatPatterns(patterns),
			"order":          fmt.Sprintf("%v", intOrDefault(tpl["order"], 0)),
			"version":        intOrNil(tpl["version"]),
			"composed_of":    "",
		}}
		rows = append(rows, row)
	}
	for name, tpl := range s.ComposableTemplates {
		if !match(name) {
			continue
		}
		patterns := tpl["index_patterns"]
		composed := []string{}
		if raw, ok := tpl["composed_of"].([]any); ok {
			for _, c := range raw {
				composed = append(composed, fmt.Sprintf("%v", c))
			}
		}
		row := catRow{values: map[string]any{
			"name":           name,
			"index_patterns": formatPatterns(patterns),
			"order":          fmt.Sprintf("%v", intOrDefault(tpl["priority"], 0)),
			"version":        intOrNil(tpl["version"]),
			"composed_of":    "[" + strings.Join(composed, ", ") + "]",
		}}
		rows = append(rows, row)
	}
	return cols, rows
}

func intOrDefault(v any, def int) int {
	if v == nil {
		return def
	}
	if f, ok := jsonv.ToFloat(v); ok {
		return int(f)
	}
	return def
}

func intOrNil(v any) any {
	if v == nil {
		return nil
	}
	if f, ok := jsonv.ToFloat(v); ok {
		return strconv.Itoa(int(f))
	}
	return nil
}

func formatPatterns(v any) string {
	items := []string{}
	switch t := v.(type) {
	case []any:
		for _, p := range t {
			items = append(items, fmt.Sprintf("%v", p))
		}
	case string:
		items = append(items, t)
	}
	return "[" + strings.Join(items, ", ") + "]"
}
