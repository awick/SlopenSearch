package main

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"slopensearch/internal/httpapi"
	"slopensearch/internal/wildcard"
)

const passwordRounds = 600_000

type securityRole struct {
	ClusterMonitor bool     `json:"cluster_monitor"`
	ReadDocuments  []string `json:"read_documents"`
	SearchIndices  []string `json:"search_indices"`
	WriteDocuments []string `json:"write_documents"`
	BulkIndices    []string `json:"bulk_indices"`
}

type securityUser struct {
	Salt         string            `json:"salt"`
	Hash         string            `json:"hash"`
	Roles        []string          `json:"roles"`
	BackendRoles []string          `json:"backend_roles"`
	Attributes   map[string]string `json:"attributes"`
	Tenants      map[string]bool   `json:"tenants"`
	salt         []byte
	key          []byte
}

type securityConfig struct {
	Users map[string]securityUser `json:"users"`
	Roles map[string]securityRole `json:"roles"`
}

func loadSecurity(path string, tlsEnabled bool) (*securityConfig, error) {
	if path == "" {
		return nil, nil
	}
	if !tlsEnabled {
		return nil, fmt.Errorf("SLOP_AUTH_FILE requires HTTPS")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg securityConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("invalid SLOP_AUTH_FILE: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("invalid trailing data in SLOP_AUTH_FILE")
	}
	if len(cfg.Users) == 0 {
		return nil, fmt.Errorf("SLOP_AUTH_FILE must define at least one user")
	}
	if _, reserved := cfg.Roles["all_access"]; reserved {
		return nil, fmt.Errorf("all_access is a built-in role")
	}
	for name, user := range cfg.Users {
		if name == "" || strings.Contains(name, ":") {
			return nil, fmt.Errorf("invalid Basic Auth username")
		}
		user.salt, _ = hex.DecodeString(user.Salt)
		user.key, _ = hex.DecodeString(user.Hash)
		if len(user.salt) != 16 || len(user.Salt) != 32 || len(user.key) != 32 || len(user.Hash) != 64 {
			return nil, fmt.Errorf("invalid password hash for user %q", name)
		}
		for _, role := range user.Roles {
			if _, ok := cfg.Roles[role]; !ok && role != "all_access" {
				return nil, fmt.Errorf("unknown role %q for user %q", role, name)
			}
		}
		cfg.Users[name] = user
	}
	return &cfg, nil
}

func (cfg *securityConfig) authenticate(r *http.Request) (string, securityUser, bool) {
	name, password, ok := r.BasicAuth()
	if !ok || len(r.Header.Values("Authorization")) != 1 {
		return "", securityUser{}, false
	}
	user, exists := cfg.Users[name]
	if !exists {
		user.salt = make([]byte, 16)
		user.key = make([]byte, 32)
	}
	key, err := pbkdf2.Key(sha256.New, password, user.salt, passwordRounds, 32)
	return name, user, err == nil && subtle.ConstantTimeCompare(key, user.key) == 1 && exists
}

func securityAction(method, path string) (string, string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	indexed := len(parts) >= 2 && parts[0] != "" && !strings.HasPrefix(parts[0], "_")
	if method == http.MethodPost || method == http.MethodPut {
		switch {
		case (len(parts) == 1 && parts[0] == "_bulk") || (len(parts) == 2 && indexed && parts[1] == "_bulk"):
			return "indices:data/write/bulk", ""
		case indexed && parts[1] == "_doc" && (len(parts) == 3 || (len(parts) == 2 && method == http.MethodPost)):
			return "indices:data/write/index", ""
		case indexed && len(parts) == 3 && parts[1] == "_create":
			return "indices:data/write/index", ""
		case indexed && len(parts) == 3 && parts[1] == "_update" && method == http.MethodPost:
			return "indices:data/write/update", ""
		case indexed && len(parts) == 2 && parts[1] == "_delete_by_query" && method == http.MethodPost:
			return "indices:data/write/delete/byquery", ""
		case indexed && len(parts) == 2 && parts[1] == "_update_by_query" && method == http.MethodPost:
			return "indices:data/write/update/byquery", ""
		case len(parts) == 3 && (indexed || parts[0] == "_all") && parts[1] == "_search" && parts[2] == "point_in_time" && method == http.MethodPost:
			return "indices:data/read/point_in_time/create", ""
		}
	}
	if method == http.MethodDelete {
		switch {
		case indexed && len(parts) == 3 && parts[1] == "_doc":
			return "indices:data/write/delete", ""
		case len(parts) == 2 && parts[0] == "_search" && parts[1] == "point_in_time":
			return "indices:data/read/point_in_time/delete", ""
		case (len(parts) == 2 || len(parts) == 3) && parts[0] == "_search" && parts[1] == "scroll":
			return "indices:data/read/scroll/clear", ""
		}
	}
	if method == http.MethodGet || method == http.MethodPost {
		switch {
		case (len(parts) == 2 || len(parts) == 3) && parts[0] == "_search" && parts[1] == "scroll":
			return "indices:data/read/scroll", ""
		case (len(parts) == 2 && parts[0] == "_search" && parts[1] == "template") ||
			(len(parts) == 3 && (indexed || parts[0] == "_all") && parts[1] == "_search" && parts[2] == "template"):
			return "indices:data/read/search/template", ""
		case (len(parts) == 2 && parts[0] == "_msearch" && parts[1] == "template") ||
			(len(parts) == 3 && (indexed || parts[0] == "_all") && parts[1] == "_msearch" && parts[2] == "template"):
			return "indices:data/read/msearch/template", ""
		case (len(parts) == 2 || len(parts) == 3) && parts[0] == "_render" && parts[1] == "template":
			return "indices:data/read/search/template/render", ""
		case len(parts) == 1 || (len(parts) == 2 && parts[0] != "" && (!strings.HasPrefix(parts[0], "_") || parts[0] == "_all")):
			switch parts[len(parts)-1] {
			case "_search":
				return "indices:data/read/search", ""
			case "_msearch":
				return "indices:data/read/msearch", ""
			}
		}
	}
	if method != http.MethodGet && method != http.MethodHead {
		return "", ""
	}
	switch path {
	case "/":
		return "cluster:monitor/main", ""
	case "/_cluster/health":
		return "cluster:monitor/health", ""
	case "/_cluster/stats":
		return "cluster:monitor/stats", ""
	case "/_nodes", "/_nodes/stats":
		return "cluster:monitor/nodes/info", ""
	}
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(segments) != 3 || (segments[1] != "_doc" && segments[1] != "_source") || segments[2] == "" {
		return "", ""
	}
	index := segments[0]
	if index == "" || strings.ContainsAny(index[:1], "_+-") || strings.ContainsAny(index, "*?,:%") || index == "." || index == ".." {
		return "", ""
	}
	return "indices:data/read/get", index
}

func (cfg *securityConfig) allowed(user securityUser, action, index string) bool {
	switch action {
	case "indices:data/write/delete/byquery":
		return cfg.allowed(user, "indices:data/read/search", index) &&
			cfg.allowed(user, "indices:data/write/delete", index)
	case "indices:data/write/update/byquery":
		return cfg.allowed(user, "indices:data/read/search", index) &&
			cfg.allowed(user, "indices:data/write/update", index)
	}
	for _, name := range user.Roles {
		if name == "all_access" {
			return true
		}
		role := cfg.Roles[name]
		if role.ClusterMonitor && strings.HasPrefix(action, "cluster:monitor/") {
			return true
		}
		var patterns []string
		switch action {
		case "indices:data/read/get":
			patterns = role.ReadDocuments
		case "indices:data/read/search", "indices:data/read/msearch",
			"indices:data/read/search/template", "indices:data/read/msearch/template",
			"indices:data/read/search/template/render",
			"indices:data/read/point_in_time/create", "indices:data/read/point_in_time/delete",
			"indices:data/read/scroll", "indices:data/read/scroll/clear":
			patterns = role.SearchIndices
		case "indices:data/write/index", "indices:data/write/update", "indices:data/write/delete":
			patterns = role.WriteDocuments
		case "indices:data/write/bulk":
			patterns = role.BulkIndices
		}
		if index == "" {
			if len(patterns) != 0 {
				return true
			}
			continue
		}
		for _, pattern := range patterns {
			if wildcard.Match(pattern, index) {
				return true
			}
		}
	}
	return false
}

func (cfg *securityConfig) wrap(next http.Handler) http.Handler {
	if cfg == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, user, ok := cfg.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="OpenSearch Security"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "Unauthorized")
			return
		}
		requestedTenant := r.Header.Get("securitytenant")
		tenantLabel := "null"
		var requestedTenantVal any
		if requestedTenant != "" {
			tenantLabel = requestedTenant
			requestedTenantVal = requestedTenant
		}
		description := fmt.Sprintf("User [name=%s, backend_roles=[%s], requestedTenant=%s]", name, strings.Join(user.BackendRoles, ", "), tenantLabel)
		if r.URL.Path == "/_plugins/_security/authinfo" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
			roles := append([]string{}, user.Roles...)
			backend := append([]string{}, user.BackendRoles...)
			attrNames := make([]string, 0, len(user.Attributes))
			for k := range user.Attributes {
				attrNames = append(attrNames, k)
			}
			slices.Sort(attrNames)
			tenants := map[string]bool{}
			for k, v := range user.Tenants {
				tenants[k] = v
			}
			peers := 0
			var principal any
			if r.TLS != nil {
				peers = len(r.TLS.PeerCertificates)
				if peers > 0 {
					principal = r.TLS.PeerCertificates[0].Subject.String()
				}
			}
			writeSecurityJSON(w, 200, map[string]any{
				"user": description, "user_name": name, "user_requested_tenant": requestedTenantVal,
				"remote_address": r.RemoteAddr, "backend_roles": backend, "roles": roles,
				"custom_attribute_names": attrNames, "tenants": tenants,
				"principal": principal, "peer_certificates": fmt.Sprint(peers), "sso_logout_url": nil,
			})
			return
		}
		action, index := securityAction(r.Method, r.URL.Path)
		if !cfg.allowed(user, action, index) {
			if action == "" {
				action = r.Method + " " + r.URL.Path
			}
			detail := map[string]any{"type": "security_exception", "reason": fmt.Sprintf("no permissions for [%s] and %s", action, description)}
			writeSecurityJSON(w, 403, map[string]any{"status": 403, "error": map[string]any{
				"root_cause": []any{detail}, "type": detail["type"], "reason": detail["reason"],
			}})
			return
		}
		r.Header.Del("Authorization")
		if index == "" && strings.HasPrefix(action, "indices:data/") && !slices.Contains(user.Roles, "all_access") {
			r = httpapi.WithIndexAccess(r, description, func(action, index string) bool {
				return cfg.allowed(user, action, index)
			})
		}
		next.ServeHTTP(w, r)
	})
}

func writeSecurityJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
