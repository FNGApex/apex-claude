// Package reflection stores sign-off self-reflections written by agents when finishing a worker slice, closing a
// feature, or checkpointing/concluding a swarm. Files live under <stateDir>/reflections/ (separate from .apex/ledger/)
// as LF-only Markdown with YAML frontmatter.
package reflection

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"apex/internal/exit"
	"apex/internal/store"
)

var (
	ErrUsage      = exit.Usage
	ErrNotFound   = exit.NotFound
	ErrTransition = exit.Transition
	ErrCorrupt    = exit.Corrupt
)

const (
	RoleSwarmOrchestrator   = "swarm-orchestrator"
	RoleFeatureOrchestrator = "feature-orchestrator"
	RoleMergeResolver       = "merge-resolver"
	RoleHardwareWatchdog    = "hardware-watchdog"
	RoleSwarmWorker         = "swarm-worker"
	RoleHITL                = "hitl"
)

const (
	StatusPending  = "pending"
	StatusConsumed = "consumed"
)

var (
	validRoles = []string{
		RoleSwarmOrchestrator,
		RoleFeatureOrchestrator,
		RoleMergeResolver,
		RoleHardwareWatchdog,
		RoleSwarmWorker,
		RoleHITL,
	}
	validStatuses = []string{StatusPending, StatusConsumed}

	slugStripRe = regexp.MustCompile(`[^a-z0-9]+`)
	plainNumRe  = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
	idRe        = regexp.MustCompile(`^\d{8}-\d{6}-\d{4,}$`)
)

// ValidRole reports whether role is a recognized swarm reflection role.
func ValidRole(role string) bool { return slices.Contains(validRoles, role) }

// ValidRoles returns a copy of all recognized roles.
func ValidRoles() []string { return slices.Clone(validRoles) }

// ValidStatus reports whether status is a valid reflection lifecycle status.
func ValidStatus(status string) bool { return slices.Contains(validStatuses, status) }

// Reflection captures one agent's structured sign-off reflection.
type Reflection struct {
	ID               string   `json:"id"`
	SwarmID          string   `json:"swarmId,omitempty"`
	FeatureID        string   `json:"featureId,omitempty"`
	RepoPath         string   `json:"repoPath,omitempty"`
	Role             string   `json:"role"`
	AgentName        string   `json:"agentName"`
	Harness          string   `json:"harness,omitempty"`
	Model            string   `json:"model,omitempty"`
	CreatedAt        string   `json:"createdAt"`
	Status           string   `json:"status"`
	ConsumedAt       string   `json:"consumedAt,omitempty"`
	ConsumedBy       string   `json:"consumedBy,omitempty"`
	Summary          string   `json:"summary"`
	WentRight        []string `json:"wentRight,omitempty"`
	WentWrong        []string `json:"wentWrong,omitempty"`
	Inconsistencies  []string `json:"inconsistencies,omitempty"`
	ToolingProposals []string `json:"toolingProposals,omitempty"`
	Evidence         []string `json:"evidence,omitempty"`
	Notes            string   `json:"notes,omitempty"`
	Path             string   `json:"path,omitempty"`
}

// Filter restricts List and BuildDigest results. Empty fields match everything; Status may also be "all".
type Filter struct {
	Status    string
	SwarmID   string
	Role      string
	FeatureID string
}

// Stats summarizes accumulated reflections in a Store.
type Stats struct {
	Pending       int            `json:"pending"`
	Consumed      int            `json:"consumed"`
	Total         int            `json:"total"`
	ByRole        map[string]int `json:"byRole"`
	BySwarm       map[string]int `json:"bySwarm"`
	OldestPending string         `json:"oldestPending,omitempty"`
	NewestPending string         `json:"newestPending,omitempty"`
}

// Store manages reflection files in a single directory (<stateDir>/reflections/).
type Store struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

// NewStore returns a Store rooted at reflectionsDir.
func NewStore(reflectionsDir string) *Store {
	return &Store{
		dir: reflectionsDir,
		now: time.Now,
	}
}

// Dir returns the reflections directory path.
func (s *Store) Dir() string { return s.dir }

// NormalizeLF converts CRLF and bare CR line endings to LF.
func NormalizeLF(str string) string {
	str = strings.ReplaceAll(str, "\r\n", "\n")
	return strings.ReplaceAll(str, "\r", "\n")
}

// Write validates, normalizes CRLF -> LF, and atomically writes a new reflection file.
func (s *Store) Write(entry Reflection) (Reflection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry = normalizeReflection(entry)
	if err := validateReflection(entry); err != nil {
		return Reflection{}, err
	}

	now := s.now().UTC()
	if entry.CreatedAt == "" {
		entry.CreatedAt = now.Format(time.RFC3339)
	}
	if entry.Status == "" {
		entry.Status = StatusPending
	}
	if entry.Status == StatusConsumed && entry.ConsumedAt == "" {
		entry.ConsumedAt = now.Format(time.RFC3339)
	}

	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Reflection{}, err
	}

	ts := parseTimestampOr(entry.CreatedAt, now).UTC().Format("20060102-150405")
	slug := makeSlug(entry.AgentName)

	seq, err := s.nextSeqLocked(ts)
	if err != nil {
		return Reflection{}, err
	}

	for {
		if entry.ID == "" || strings.HasPrefix(entry.ID, ts+"-") {
			entry.ID = fmt.Sprintf("%s-%04d", ts, seq)
		}
		filename := fmt.Sprintf("%s-%04d-%s-%s.md", ts, seq, entry.Role, slug)
		data := render(entry)
		err := store.Write(s.dir, filename, data, os.Link)
		if err == nil {
			entry.Path = filepath.Join(s.dir, filename)
			return entry, nil
		}
		if errors.Is(err, os.ErrExist) {
			seq++
			continue
		}
		return Reflection{}, err
	}
}

// List returns reflections matching filter, sorted newest-first by CreatedAt then ID.
func (s *Store) List(filter Filter) ([]Reflection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validateFilter(filter); err != nil {
		return nil, err
	}
	all, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}
	out := make([]Reflection, 0, len(all))
	for _, r := range all {
		if matchesFilter(r, filter) {
			out = append(out, r)
		}
	}
	sortNewestFirst(out)
	return out, nil
}

// Show reads and parses the reflection with the given ID.
func (s *Store) Show(id string) (Reflection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id = strings.TrimSpace(id)
	if id == "" {
		return Reflection{}, fmt.Errorf("%w: reflection id is required", ErrUsage)
	}
	all, err := s.loadAllLocked()
	if err != nil {
		return Reflection{}, err
	}
	for _, r := range all {
		if r.ID == id {
			return r, nil
		}
	}
	return Reflection{}, fmt.Errorf("%w: reflection %q", ErrNotFound, id)
}

// Consume atomically marks the specified pending reflections as consumed with cycleNote.
// Already-consumed reflections are left untouched (idempotent) and omitted from the returned slice.
// All requested IDs must exist before any file is updated.
func (s *Store) Consume(ids []string, cycleNote string) ([]Reflection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	note := strings.TrimSpace(NormalizeLF(cycleNote))
	if note == "" {
		return nil, fmt.Errorf("%w: cycle note is required", ErrUsage)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: at least one reflection id is required (or use ConsumeAll)", ErrUsage)
	}

	all, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Reflection, len(all))
	for _, r := range all {
		byID[r.ID] = r
	}

	seen := make(map[string]bool, len(ids))
	var targets []Reflection
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return nil, fmt.Errorf("%w: reflection id cannot be empty", ErrUsage)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		r, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: reflection %q", ErrNotFound, id)
		}
		if r.Status == StatusConsumed {
			continue
		}
		targets = append(targets, r)
	}

	return s.markConsumedLocked(targets, note)
}

// ConsumeAll atomically marks all pending reflections as consumed with cycleNote.
func (s *Store) ConsumeAll(cycleNote string) ([]Reflection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	note := strings.TrimSpace(NormalizeLF(cycleNote))
	if note == "" {
		return nil, fmt.Errorf("%w: cycle note is required", ErrUsage)
	}
	all, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}
	var targets []Reflection
	for _, r := range all {
		if r.Status == StatusPending {
			targets = append(targets, r)
		}
	}
	sortNewestFirst(targets)
	return s.markConsumedLocked(targets, note)
}

func (s *Store) markConsumedLocked(targets []Reflection, note string) ([]Reflection, error) {
	consumedAt := s.now().UTC().Format(time.RFC3339)
	out := make([]Reflection, 0, len(targets))
	for _, r := range targets {
		r.Status = StatusConsumed
		r.ConsumedAt = consumedAt
		r.ConsumedBy = note
		name := filepath.Base(r.Path)
		if err := store.Write(s.dir, name, render(r), os.Rename); err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Stats returns counts and timestamp bounds across all stored reflections.
func (s *Store) Stats() (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	all, err := s.loadAllLocked()
	if err != nil {
		return Stats{}, err
	}
	st := Stats{
		ByRole:  map[string]int{},
		BySwarm: map[string]int{},
	}
	for _, r := range all {
		st.Total++
		st.ByRole[r.Role]++
		if r.SwarmID != "" {
			st.BySwarm[r.SwarmID]++
		}
		switch r.Status {
		case StatusPending:
			st.Pending++
			if st.OldestPending == "" || r.CreatedAt < st.OldestPending {
				st.OldestPending = r.CreatedAt
			}
			if st.NewestPending == "" || r.CreatedAt > st.NewestPending {
				st.NewestPending = r.CreatedAt
			}
		case StatusConsumed:
			st.Consumed++
		}
	}
	return st, nil
}

// BuildDigest generates a structured Markdown digest grouped by category and role, ready for an Improvement Cycle agent.
func (s *Store) BuildDigest(filter Filter) (string, error) {
	items, err := s.List(filter)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("# Reflection Digest\n\n")

	pending, consumed := 0, 0
	for _, r := range items {
		if r.Status == StatusConsumed {
			consumed++
		} else {
			pending++
		}
	}
	fmt.Fprintf(&b, "- Total reflections: %d (%d pending, %d consumed)\n", len(items), pending, consumed)
	if filter.Status != "" {
		fmt.Fprintf(&b, "- Filter status: %s\n", filter.Status)
	}
	if filter.SwarmID != "" {
		fmt.Fprintf(&b, "- Filter swarm: %s\n", filter.SwarmID)
	}
	if filter.Role != "" {
		fmt.Fprintf(&b, "- Filter role: %s\n", filter.Role)
	}
	if filter.FeatureID != "" {
		fmt.Fprintf(&b, "- Filter feature: %s\n", filter.FeatureID)
	}
	b.WriteString("\n")

	if len(items) == 0 {
		b.WriteString("_No matching reflections._\n")
		return b.String(), nil
	}

	// Summaries grouped by role.
	writeDigestSummaries(&b, items)

	categories := []struct {
		heading string
		extract func(Reflection) []string
	}{
		{"Went Wrong", func(r Reflection) []string { return r.WentWrong }},
		{"Inconsistencies", func(r Reflection) []string { return r.Inconsistencies }},
		{"Tooling Proposals", func(r Reflection) []string { return r.ToolingProposals }},
		{"Went Right", func(r Reflection) []string { return r.WentRight }},
		{"Evidence", func(r Reflection) []string { return r.Evidence }},
	}

	for _, cat := range categories {
		grouped := map[string][]string{}
		for _, r := range items {
			entries := cat.extract(r)
			if len(entries) == 0 {
				continue
			}
			src := formatSourceTag(r)
			for _, item := range entries {
				grouped[r.Role] = append(grouped[r.Role], fmt.Sprintf("[%s] %s", src, item))
			}
		}
		if len(grouped) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n", cat.heading)
		for _, role := range sortedKeys(grouped) {
			fmt.Fprintf(&b, "### %s\n\n", role)
			for _, line := range grouped[role] {
				writeBullet(&b, line)
			}
			b.WriteString("\n")
		}
	}

	// Detailed Notes (only if any reflection contains notes).
	var withNotes []Reflection
	for _, r := range items {
		if strings.TrimSpace(r.Notes) != "" {
			withNotes = append(withNotes, r)
		}
	}
	if len(withNotes) > 0 {
		b.WriteString("## Notes\n\n")
		for _, r := range withNotes {
			fmt.Fprintf(&b, "### %s (%s)\n\n", r.ID, formatSourceTag(r))
			b.WriteString(strings.TrimRight(r.Notes, "\n"))
			b.WriteString("\n\n")
		}
	}

	return strings.TrimRight(b.String(), "\n") + "\n", nil
}

func writeDigestSummaries(b *strings.Builder, items []Reflection) {
	grouped := map[string][]Reflection{}
	for _, r := range items {
		if strings.TrimSpace(r.Summary) != "" {
			grouped[r.Role] = append(grouped[r.Role], r)
		}
	}
	if len(grouped) == 0 {
		return
	}
	b.WriteString("## Summaries\n\n")
	for _, role := range sortedKeys(grouped) {
		fmt.Fprintf(b, "### %s\n\n", role)
		for _, r := range grouped[role] {
			writeBullet(b, fmt.Sprintf("[%s] %s", formatSourceTag(r), r.Summary))
		}
		b.WriteString("\n")
	}
}

func formatSourceTag(r Reflection) string {
	var parts []string
	parts = append(parts, r.ID)
	parts = append(parts, r.AgentName)
	if r.SwarmID != "" {
		parts = append(parts, "swarm="+r.SwarmID)
	}
	if r.FeatureID != "" {
		parts = append(parts, "feature="+r.FeatureID)
	}
	return strings.Join(parts, " | ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *Store) loadAllLocked() ([]Reflection, error) {
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Reflection
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		p := filepath.Join(s.dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		r, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		r.Path = p
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) nextSeqLocked(ts string) (int, error) {
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	prefix := ts + "-"
	maxSeq := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		rest := strings.TrimPrefix(e.Name(), prefix)
		seqPart, _, ok := strings.Cut(rest, "-")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(seqPart); err == nil && n > maxSeq {
			maxSeq = n
		}
	}
	return maxSeq + 1, nil
}

func sortNewestFirst(items []Reflection) {
	sort.SliceStable(items, func(i, j int) bool {
		ti, oki := parseRFC3339(items[i].CreatedAt)
		tj, okj := parseRFC3339(items[j].CreatedAt)
		if oki && okj && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if items[i].CreatedAt != items[j].CreatedAt {
			return items[i].CreatedAt > items[j].CreatedAt
		}
		return items[i].ID > items[j].ID
	})
}

func parseRFC3339(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func parseTimestampOr(s string, fallback time.Time) time.Time {
	if t, ok := parseRFC3339(s); ok {
		return t
	}
	return fallback
}

func normalizeReflection(r Reflection) Reflection {
	r.ID = strings.TrimSpace(NormalizeLF(r.ID))
	r.SwarmID = strings.TrimSpace(NormalizeLF(r.SwarmID))
	r.FeatureID = strings.TrimSpace(NormalizeLF(r.FeatureID))
	r.RepoPath = strings.TrimSpace(NormalizeLF(r.RepoPath))
	r.Role = strings.TrimSpace(NormalizeLF(r.Role))
	r.AgentName = strings.TrimSpace(NormalizeLF(r.AgentName))
	r.Harness = strings.TrimSpace(NormalizeLF(r.Harness))
	r.Model = strings.TrimSpace(NormalizeLF(r.Model))
	r.CreatedAt = strings.TrimSpace(NormalizeLF(r.CreatedAt))
	r.Status = strings.TrimSpace(NormalizeLF(r.Status))
	r.ConsumedAt = strings.TrimSpace(NormalizeLF(r.ConsumedAt))
	r.ConsumedBy = strings.TrimSpace(NormalizeLF(r.ConsumedBy))
	r.Summary = strings.TrimSpace(NormalizeLF(r.Summary))
	r.WentRight = normalizeList(r.WentRight)
	r.WentWrong = normalizeList(r.WentWrong)
	r.Inconsistencies = normalizeList(r.Inconsistencies)
	r.ToolingProposals = normalizeList(r.ToolingProposals)
	r.Evidence = normalizeList(r.Evidence)
	r.Notes = strings.TrimRight(NormalizeLF(r.Notes), "\n")
	return r
}

func normalizeList(items []string) []string {
	var out []string
	for _, item := range items {
		norm := strings.TrimSpace(NormalizeLF(item))
		if norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func validateReflection(r Reflection) error {
	if !ValidRole(r.Role) {
		return fmt.Errorf("%w: invalid role %q (want one of %s)", ErrUsage, r.Role, strings.Join(validRoles, ", "))
	}
	if r.AgentName == "" {
		return fmt.Errorf("%w: agent name is required", ErrUsage)
	}
	if strings.ContainsAny(r.AgentName, "/\\") || strings.IndexFunc(r.AgentName, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: invalid agent name %q", ErrUsage, r.AgentName)
	}
	if r.Status != "" && !ValidStatus(r.Status) {
		return fmt.Errorf("%w: invalid status %q (want pending or consumed)", ErrUsage, r.Status)
	}
	hasContent := r.Summary != "" ||
		len(r.WentRight) > 0 ||
		len(r.WentWrong) > 0 ||
		len(r.Inconsistencies) > 0 ||
		len(r.ToolingProposals) > 0 ||
		len(r.Evidence) > 0 ||
		strings.TrimSpace(r.Notes) != ""
	if !hasContent {
		return fmt.Errorf("%w: reflection requires a summary or at least one finding", ErrUsage)
	}
	if r.ID != "" && !idRe.MatchString(r.ID) && (strings.ContainsAny(r.ID, "/\\") || strings.IndexFunc(r.ID, unicode.IsControl) >= 0) {
		return fmt.Errorf("%w: invalid id %q", ErrUsage, r.ID)
	}
	return nil
}

func validateFilter(f Filter) error {
	switch f.Status {
	case "", "all", StatusPending, StatusConsumed:
	default:
		return fmt.Errorf("%w: invalid status filter %q (want pending, consumed, or all)", ErrUsage, f.Status)
	}
	if f.Role != "" && !ValidRole(f.Role) {
		return fmt.Errorf("%w: invalid role filter %q", ErrUsage, f.Role)
	}
	return nil
}

func matchesFilter(r Reflection, f Filter) bool {
	if f.Status != "" && f.Status != "all" && r.Status != f.Status {
		return false
	}
	if f.SwarmID != "" && r.SwarmID != f.SwarmID {
		return false
	}
	if f.Role != "" && r.Role != f.Role {
		return false
	}
	if f.FeatureID != "" && r.FeatureID != f.FeatureID {
		return false
	}
	return true
}

func makeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugStripRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if s == "" {
		return "entry"
	}
	return s
}

func render(r Reflection) []byte {
	r = normalizeReflection(r)
	var b strings.Builder
	b.WriteString("---\n")
	writeKV := func(k, v string, omitEmpty bool) {
		if omitEmpty && v == "" {
			return
		}
		fmt.Fprintf(&b, "%s: %s\n", k, yamlFormatScalar(v))
	}
	writeKV("id", r.ID, false)
	writeKV("swarmId", r.SwarmID, true)
	writeKV("featureId", r.FeatureID, true)
	writeKV("repoPath", r.RepoPath, true)
	writeKV("role", r.Role, false)
	writeKV("agentName", r.AgentName, false)
	writeKV("harness", r.Harness, true)
	writeKV("model", r.Model, true)
	writeKV("createdAt", r.CreatedAt, false)
	writeKV("status", r.Status, false)
	writeKV("consumedAt", r.ConsumedAt, true)
	writeKV("consumedBy", r.ConsumedBy, true)
	b.WriteString("---\n\n")

	b.WriteString("## Summary\n\n")
	if r.Summary != "" {
		b.WriteString(r.Summary)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	writeSection := func(heading string, items []string) {
		fmt.Fprintf(&b, "## %s\n\n", heading)
		for _, item := range items {
			writeBullet(&b, item)
		}
		if len(items) > 0 {
			b.WriteString("\n")
		}
	}

	writeSection("Went Right", r.WentRight)
	writeSection("Went Wrong", r.WentWrong)
	writeSection("Inconsistencies", r.Inconsistencies)
	writeSection("Tooling Proposals", r.ToolingProposals)
	writeSection("Evidence", r.Evidence)

	b.WriteString("## Notes\n")
	if r.Notes != "" {
		b.WriteString("\n")
		b.WriteString(r.Notes)
		b.WriteString("\n")
	}
	return []byte(b.String())
}

func writeBullet(b *strings.Builder, item string) {
	lines := strings.Split(item, "\n")
	fmt.Fprintf(b, "- %s\n", lines[0])
	for _, cont := range lines[1:] {
		if cont == "" {
			b.WriteString("\n")
		} else {
			fmt.Fprintf(b, "  %s\n", cont)
		}
	}
}

var canonicalHeadings = map[string]string{
	"## Summary":           "summary",
	"## Went Right":        "wentRight",
	"## Went Wrong":        "wentWrong",
	"## Inconsistencies":   "inconsistencies",
	"## Tooling Proposals": "toolingProposals",
	"## Evidence":          "evidence",
	"## Notes":             "notes",
}

// Parse reads a reflection Markdown+YAML-frontmatter document, normalizing CRLF/CR to LF.
func Parse(data []byte) (Reflection, error) {
	s := NormalizeLF(string(data))
	if !strings.HasPrefix(s, "---\n") {
		return Reflection{}, fmt.Errorf("%w: missing YAML frontmatter", ErrCorrupt)
	}
	rest := s[len("---\n"):]
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		if head, ok = strings.CutSuffix(rest, "\n---"); !ok {
			return Reflection{}, fmt.Errorf("%w: unterminated YAML frontmatter", ErrCorrupt)
		}
	}

	var r Reflection
	seen := map[string]bool{}
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, rawVal, ok := strings.Cut(line, ":")
		if !ok {
			return Reflection{}, fmt.Errorf("%w: bad frontmatter line %q", ErrCorrupt, line)
		}
		k = strings.TrimSpace(k)
		if seen[k] {
			return Reflection{}, fmt.Errorf("%w: duplicate frontmatter key %q", ErrCorrupt, k)
		}
		seen[k] = true
		val, err := yamlParseScalar(strings.TrimSpace(rawVal))
		if err != nil {
			return Reflection{}, fmt.Errorf("%w: bad value for %q: %v", ErrCorrupt, k, err)
		}
		switch k {
		case "id":
			r.ID = val
		case "swarmId":
			r.SwarmID = val
		case "featureId":
			r.FeatureID = val
		case "repoPath":
			r.RepoPath = val
		case "role":
			r.Role = val
		case "agentName":
			r.AgentName = val
		case "harness":
			r.Harness = val
		case "model":
			r.Model = val
		case "createdAt":
			r.CreatedAt = val
		case "status":
			r.Status = val
		case "consumedAt":
			r.ConsumedAt = val
		case "consumedBy":
			r.ConsumedBy = val
		default:
			return Reflection{}, fmt.Errorf("%w: unknown frontmatter key %q", ErrCorrupt, k)
		}
	}

	for _, req := range []string{"id", "role", "agentName", "createdAt", "status"} {
		if !seen[req] {
			return Reflection{}, fmt.Errorf("%w: missing required frontmatter key %q", ErrCorrupt, req)
		}
	}
	if !ValidRole(r.Role) {
		return Reflection{}, fmt.Errorf("%w: invalid role %q", ErrCorrupt, r.Role)
	}
	if !ValidStatus(r.Status) {
		return Reflection{}, fmt.Errorf("%w: invalid status %q", ErrCorrupt, r.Status)
	}

	sections := parseSections(body)
	r.Summary = strings.Trim(sections["summary"], "\n")
	r.WentRight = parseBulletList(sections["wentRight"])
	r.WentWrong = parseBulletList(sections["wentWrong"])
	r.Inconsistencies = parseBulletList(sections["inconsistencies"])
	r.ToolingProposals = parseBulletList(sections["toolingProposals"])
	r.Evidence = parseBulletList(sections["evidence"])
	r.Notes = strings.Trim(sections["notes"], "\n")

	return r, nil
}

// parseSections splits body by the canonical reflection headings while ignoring lines inside fenced code blocks.
// Once "## Notes" begins, all remaining lines are kept verbatim in Notes so notes may include arbitrary headings.
func parseSections(body string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(body, "\n")
	var current string
	var buf []string
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	flush := func() {
		if current != "" {
			out[current] = strings.Join(buf, "\n")
		}
		buf = nil
	}

	for _, line := range lines {
		if current == "notes" {
			buf = append(buf, line)
			continue
		}
		trimmed := strings.TrimSpace(line)
		if ch, n := fenceMarker(trimmed); n >= 3 {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
			} else if ch == fenceChar && n >= fenceLen && strings.Trim(trimmed, string(ch)) == "" {
				inFence = false
			}
			buf = append(buf, line)
			continue
		}
		if !inFence {
			if key, ok := canonicalHeadings[trimmed]; ok {
				flush()
				current = key
				continue
			}
		}
		if current != "" {
			buf = append(buf, line)
		}
	}
	flush()
	return out
}

func fenceMarker(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return ch, n
}

func parseBulletList(section string) []string {
	section = strings.Trim(section, "\n")
	if section == "" {
		return nil
	}
	var items []string
	var cur *strings.Builder
	pendingBlanks := 0
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			if cur != nil {
				items = append(items, strings.TrimRight(cur.String(), "\n"))
			}
			cur = &strings.Builder{}
			cur.WriteString(line[2:])
			pendingBlanks = 0
			continue
		}
		if cur == nil {
			continue
		}
		if strings.TrimSpace(line) == "" {
			pendingBlanks++
			continue
		}
		if strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t") {
			for range pendingBlanks {
				cur.WriteByte('\n')
			}
			pendingBlanks = 0
			cur.WriteByte('\n')
			if strings.HasPrefix(line, "  ") {
				cur.WriteString(line[2:])
			} else {
				cur.WriteString(line[1:])
			}
			continue
		}
		// Unindented continuation line.
		for range pendingBlanks {
			cur.WriteByte('\n')
		}
		pendingBlanks = 0
		cur.WriteByte('\n')
		cur.WriteString(line)
	}
	if cur != nil {
		items = append(items, strings.TrimRight(cur.String(), "\n"))
	}
	return items
}

func yamlNeedsQuoting(s string) bool {
	if s == "" {
		return true
	}
	if s != strings.TrimSpace(s) {
		return true
	}
	switch strings.ToLower(s) {
	case "true", "false", "null", "~", "yes", "no", "on", "off", "y", "n":
		return true
	}
	if plainNumRe.MatchString(s) {
		return true
	}
	first := s[0]
	if strings.ContainsRune("-?:,[]{}#&*!|>'\"%@`", rune(first)) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") || strings.Contains(s, " #") || strings.ContainsAny(s, "\"'\\[]{},") {
		return true
	}
	return false
}

func yamlFormatScalar(s string) string {
	if !yamlNeedsQuoting(s) {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func yamlParseScalar(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if raw[0] == '"' {
		if len(raw) < 2 || raw[len(raw)-1] != '"' {
			return "", fmt.Errorf("unterminated double-quoted string")
		}
		return yamlUnescapeDouble(raw[1 : len(raw)-1])
	}
	if raw[0] == '\'' {
		if len(raw) < 2 || raw[len(raw)-1] != '\'' {
			return "", fmt.Errorf("unterminated single-quoted string")
		}
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'"), nil
	}
	return raw, nil
}

func yamlUnescapeDouble(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("trailing backslash")
		}
		switch s[i] {
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		case '/':
			b.WriteByte('/')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case '0':
			b.WriteByte(0)
		case 'u':
			if i+4 >= len(s) {
				return "", fmt.Errorf("short \\u escape")
			}
			v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", fmt.Errorf("invalid \\u escape %q", s[i+1:i+5])
			}
			b.WriteRune(rune(v))
			i += 4
		case 'x':
			if i+2 >= len(s) {
				return "", fmt.Errorf("short \\x escape")
			}
			v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			if err != nil {
				return "", fmt.Errorf("invalid \\x escape %q", s[i+1:i+3])
			}
			b.WriteByte(byte(v))
			i += 2
		default:
			return "", fmt.Errorf("unknown escape \\%c", s[i])
		}
	}
	return b.String(), nil
}
