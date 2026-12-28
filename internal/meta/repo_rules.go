package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type RoutingRule struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	PathPattern string    `json:"path_pattern"`
	MinSize     int64     `json:"min_size"`
	MaxSize     int64     `json:"max_size"`
	BackendIDs  []string  `json:"backend_ids"`
	Priority    int       `json:"priority"`
	StopOnMatch bool      `json:"stop_on_match"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
}

func (s *Store) CreateRoutingRule(ctx context.Context, r *RoutingRule) error {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("rule name is required")
	}
	if strings.TrimSpace(r.PathPattern) == "" {
		r.PathPattern = "/**"
	}
	if r.Priority == 0 {
		r.Priority = 100
	}
	if r.BackendIDs == nil {
		r.BackendIDs = []string{}
	}
	bJSON, err := json.Marshal(r.BackendIDs)
	if err != nil {
		return err
	}
	r.CreatedAt = time.Now().UTC()
	stop := 0
	if r.StopOnMatch {
		stop = 1
	}
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO routing_rules (id, name, path_pattern, min_size, max_size, backend_ids, priority, stop_on_match, enabled, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.Name, r.PathPattern, r.MinSize, r.MaxSize, string(bJSON), r.Priority, stop, enabled, r.CreatedAt)
	return err
}

func (s *Store) UpdateRoutingRule(ctx context.Context, r *RoutingRule) error {
	if r.BackendIDs == nil {
		r.BackendIDs = []string{}
	}
	bJSON, err := json.Marshal(r.BackendIDs)
	if err != nil {
		return err
	}
	stop := 0
	if r.StopOnMatch {
		stop = 1
	}
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE routing_rules
		SET name = ?, path_pattern = ?, min_size = ?, max_size = ?, backend_ids = ?, priority = ?, stop_on_match = ?, enabled = ?
		WHERE id = ?
	`, r.Name, r.PathPattern, r.MinSize, r.MaxSize, string(bJSON), r.Priority, stop, enabled, r.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteRoutingRule(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM routing_rules WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetRoutingRuleByID(ctx context.Context, id string) (*RoutingRule, error) {
	var r RoutingRule
	var bJSON string
	var stop, enabled int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, path_pattern, min_size, max_size, backend_ids, priority, stop_on_match, enabled, created_at
		FROM routing_rules WHERE id = ?
	`, id).Scan(&r.ID, &r.Name, &r.PathPattern, &r.MinSize, &r.MaxSize, &bJSON, &r.Priority, &stop, &enabled, &r.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(bJSON), &r.BackendIDs)
	r.StopOnMatch = stop == 1
	r.Enabled = enabled == 1
	return &r, nil
}

func (s *Store) ListRoutingRules(ctx context.Context, enabledOnly bool) ([]RoutingRule, error) {
	q := `
		SELECT id, name, path_pattern, min_size, max_size, backend_ids, priority, stop_on_match, enabled, created_at
		FROM routing_rules
	`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY priority ASC, created_at ASC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RoutingRule
	for rows.Next() {
		var r RoutingRule
		var bJSON string
		var stop, enabled int
		if err := rows.Scan(&r.ID, &r.Name, &r.PathPattern, &r.MinSize, &r.MaxSize, &bJSON, &r.Priority, &stop, &enabled, &r.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(bJSON), &r.BackendIDs)
		r.StopOnMatch = stop == 1
		r.Enabled = enabled == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// MatchPathPattern matches nodePath against glob patterns supporting recursive "/**",
// single-level "/*", basename extension globs ("*.jpg"), and exact path matches.
func MatchPathPattern(pattern, nodePath string) bool {
	pat := strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	np := CleanPath(nodePath)
	if pat == "" || pat == "*" || pat == "/**" || pat == "**" {
		return true
	}
	// Basename glob (e.g., "*.jpg", "*.md") when pattern has no slash.
	if !strings.Contains(pat, "/") {
		matched, err := path.Match(strings.ToLower(pat), strings.ToLower(path.Base(np)))
		return err == nil && matched
	}
	if !strings.HasPrefix(pat, "/") {
		pat = "/" + pat
	}
	// Recursive prefix match: "/notes/**" matches "/notes/a.md" and "/notes/sub/b.md".
	if strings.HasSuffix(pat, "/**") {
		prefix := strings.TrimSuffix(pat, "/**")
		if prefix == "" {
			return true
		}
		return np == prefix || strings.HasPrefix(np, prefix+"/")
	}
	// Recursive extension match: "/photos/**/*.jpg"
	if idx := strings.Index(pat, "/**/"); idx >= 0 {
		prefix := pat[:idx]
		suffix := pat[idx+4:]
		if prefix != "" && !strings.HasPrefix(np, prefix+"/") {
			return false
		}
		if matched, err := path.Match(strings.ToLower(suffix), strings.ToLower(path.Base(np))); err == nil && matched {
			return true
		}
		return false
	}
	matched, err := path.Match(strings.ToLower(pat), strings.ToLower(np))
	return err == nil && matched
}

// ResolveTargetBackends evaluates enabled routing rules in priority ASC order for (nodePath, size).
// Falls back to all enabledBackends if no rule matches.
func (s *Store) ResolveTargetBackends(ctx context.Context, nodePath string, size int64, enabledBackends []RemoteBackend) ([]RemoteBackend, error) {
	if len(enabledBackends) == 0 {
		return nil, nil
	}
	rules, err := s.ListRoutingRules(ctx, true)
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return enabledBackends, nil
	}

	byID := make(map[string]RemoteBackend, len(enabledBackends))
	for _, b := range enabledBackends {
		byID[b.ID] = b
	}

	selected := make(map[string]RemoteBackend)
	matchedAny := false
	for _, rule := range rules {
		if rule.MinSize > 0 && size < rule.MinSize {
			continue
		}
		if rule.MaxSize > 0 && size > rule.MaxSize {
			continue
		}
		if !MatchPathPattern(rule.PathPattern, nodePath) {
			continue
		}
		matchedAny = true
		for _, bid := range rule.BackendIDs {
			if b, ok := byID[bid]; ok {
				selected[bid] = b
			}
		}
		if rule.StopOnMatch {
			break
		}
	}

	if !matchedAny {
		return enabledBackends, nil
	}
	out := make([]RemoteBackend, 0, len(selected))
	for _, b := range selected {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}
