// Package ledger stores an Agent's work items: one numbered markdown file per item under <main>/<state>/ledger/<agent>/,
// where <state> is .apex or, on the legacy layout, .claude. The binary owns each item's frontmatter; the model owns its
// body.
package ledger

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
	"time"
	"unicode"

	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/store"
)

var (
	ErrUsage      = exit.Usage
	ErrNotFound   = exit.NotFound
	ErrTransition = exit.Transition
	ErrCorrupt    = exit.Corrupt
)

const (
	StatusOpen       = "open"
	StatusInProgress = "in-progress"
	StatusClosed     = "closed"
)

var (
	kinds    = []string{"task", "followup"}
	statuses = []string{StatusOpen, StatusInProgress, StatusClosed}

	agentRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	idRe    = regexp.MustCompile(`^[0-9]+$`)
)

// ExtraField preserves an unknown YAML frontmatter property (such as Obsidian tags or custom metadata) verbatim across
// round-trips without rejecting the item.
type ExtraField struct {
	Key string
	Raw string
}

type Item struct {
	ID           int
	Title        string
	Kind         string
	Status       string
	Created      string
	Closed       string
	Reason       string
	ClaimedBy    string
	ClaimedUntil string
	Extra        []ExtraField
	Body         string
}

// IsClaimActive reports whether the item currently holds a non-expired claim at now.
func (it Item) IsClaimActive(now time.Time) bool {
	if it.ClaimedBy == "" || it.ClaimedUntil == "" {
		return false
	}
	until, err := time.Parse(time.RFC3339, it.ClaimedUntil)
	if err != nil {
		return false
	}
	return until.After(now)
}

const bodyTemplate = "## Goal\n\n## Approach\n\n## Log\n\n## Outcome\n"

// formatYAMLValue quotes values containing YAML indicator characters (such as ": " in "done: shipped" or "#") so
// standard YAML parsers and tools like Obsidian parse every ledger item cleanly.
func formatYAMLValue(v string) string {
	if needsYAMLQuote(v) {
		return strconv.Quote(v)
	}
	return v
}

func needsYAMLQuote(v string) bool {
	if v == "" {
		return true
	}
	if strings.TrimSpace(v) != v {
		return true
	}
	if strings.Contains(v, ": ") || strings.HasSuffix(v, ":") || strings.Contains(v, " #") || strings.HasPrefix(v, "#") {
		return true
	}
	switch v[0] {
	case '"', '\'', '[', '{', '>', '|', '!', '&', '*', '%', '@', '`', ',', '?', '-':
		return true
	}
	if strings.ContainsAny(v, "\"\\") {
		return true
	}
	return false
}

func parseYAMLValue(raw string) (string, error) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		u, err := strconv.Unquote(raw)
		if err != nil {
			return "", fmt.Errorf("invalid quoted value %q: %w", raw, err)
		}
		return u, nil
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'"), nil
	}
	return raw, nil
}

func (it *Item) render() []byte {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "id: %03d\ntitle: %s\nkind: %s\nstatus: %s\ncreated: %s\n",
		it.ID, formatYAMLValue(it.Title), it.Kind, it.Status, it.Created)
	if it.Closed != "" {
		fmt.Fprintf(&b, "closed: %s\nreason: %s\n", it.Closed, formatYAMLValue(it.Reason))
	}
	if it.ClaimedBy != "" && it.ClaimedUntil != "" {
		fmt.Fprintf(&b, "claimed_by: %s\nclaimed_until: %s\n", formatYAMLValue(it.ClaimedBy), it.ClaimedUntil)
	}
	for _, ef := range it.Extra {
		b.WriteString(ef.Raw)
		b.WriteByte('\n')
	}
	b.WriteString("---\n")
	b.WriteString(it.Body)
	return []byte(b.String())
}

// parse validates binary-owned frontmatter keys while preserving unknown YAML properties verbatim.
func parse(data []byte) (Item, error) {
	s := string(data)
	if strings.HasPrefix(s, "---\r\n") {
		return Item{}, fmt.Errorf("%w: CRLF line endings", ErrCorrupt)
	}
	if !strings.HasPrefix(s, "---\n") {
		return Item{}, fmt.Errorf("%w: missing frontmatter", ErrCorrupt)
	}
	s = s[len("---\n"):]
	head, body, ok := strings.Cut(s, "\n---\n")
	if !ok {
		if head, ok = strings.CutSuffix(s, "\n---"); !ok {
			return Item{}, fmt.Errorf("%w: unterminated frontmatter", ErrCorrupt)
		}
	}
	it := Item{Body: body}
	seen := map[string]bool{}
	lines := strings.Split(head, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.IndexFunc(line, unicode.IsControl) >= 0 {
			return Item{}, fmt.Errorf("%w: control character in frontmatter line %q", ErrCorrupt, line)
		}
		// Indented continuation line belongs to the preceding unknown property (e.g. YAML list under tags:).
		if len(it.Extra) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "- ")) {
			it.Extra[len(it.Extra)-1].Raw += "\n" + line
			continue
		}
		var k, v string
		if kk, vv, found := strings.Cut(line, ": "); found {
			k, v = kk, vv
		} else if strings.HasSuffix(line, ":") && len(line) > 1 && !strings.ContainsAny(line[:len(line)-1], " \t") {
			// Block-style YAML key such as "tags:" followed by indented items.
			k, v = line[:len(line)-1], ""
		} else {
			return Item{}, fmt.Errorf("%w: bad frontmatter line %q", ErrCorrupt, line)
		}
		if k == "" || strings.ContainsAny(k, " \t") {
			return Item{}, fmt.Errorf("%w: bad frontmatter key %q", ErrCorrupt, k)
		}
		if seen[k] {
			return Item{}, fmt.Errorf("%w: duplicate key %q", ErrCorrupt, k)
		}
		seen[k] = true
		switch k {
		case "id", "title", "kind", "status", "created", "closed", "reason", "claimed_by", "claimed_until":
			parsed, err := parseYAMLValue(v)
			if err != nil {
				return Item{}, fmt.Errorf("%w: %s: %v", ErrCorrupt, k, err)
			}
			if err := checkLine(k, parsed); err != nil {
				return Item{}, fmt.Errorf("%w: %v", ErrCorrupt, err)
			}
			switch k {
			case "id":
				n, err := strconv.Atoi(parsed)
				if !idRe.MatchString(parsed) || err != nil {
					return Item{}, fmt.Errorf("%w: bad id %q", ErrCorrupt, parsed)
				}
				it.ID = n
			case "title":
				it.Title = parsed
			case "kind":
				it.Kind = parsed
			case "status":
				it.Status = parsed
			case "created":
				it.Created = parsed
			case "closed":
				it.Closed = parsed
			case "reason":
				it.Reason = parsed
			case "claimed_by":
				it.ClaimedBy = parsed
			case "claimed_until":
				if _, err := time.Parse(time.RFC3339, parsed); err != nil {
					return Item{}, fmt.Errorf("%w: bad claimed_until %q", ErrCorrupt, parsed)
				}
				it.ClaimedUntil = parsed
			}
		default:
			it.Extra = append(it.Extra, ExtraField{Key: k, Raw: line})
		}
	}
	for _, k := range []string{"id", "title", "kind", "status", "created"} {
		if !seen[k] {
			return Item{}, fmt.Errorf("%w: missing %s", ErrCorrupt, k)
		}
	}
	if !ValidKind(it.Kind) {
		return Item{}, fmt.Errorf("%w: bad kind %q", ErrCorrupt, it.Kind)
	}
	if !ValidStatus(it.Status) {
		return Item{}, fmt.Errorf("%w: bad status %q", ErrCorrupt, it.Status)
	}
	closed := it.Status == StatusClosed
	if closed != (it.Closed != "") || closed != (it.Reason != "") {
		return Item{}, fmt.Errorf("%w: closed and reason must be set exactly when status is closed", ErrCorrupt)
	}
	if (it.ClaimedBy != "") != (it.ClaimedUntil != "") {
		return Item{}, fmt.Errorf("%w: claimed_by and claimed_until must be set together", ErrCorrupt)
	}
	return it, nil
}

// checkLine keeps a frontmatter value to one printable line, so no value can inject a key or a terminal control.
func checkLine(field, v string) error {
	if v == "" {
		return fmt.Errorf("%s is empty", field)
	}
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("%s must be one line without control characters", field)
	}
	return nil
}

// ValidKind reports whether k is an item kind.
func ValidKind(k string) bool { return slices.Contains(kinds, k) }

// ValidStatus reports whether s is an item status.
func ValidStatus(s string) bool { return slices.Contains(statuses, s) }

// CheckAgent validates an Agent name before it becomes a path segment.
func CheckAgent(agent string) error {
	if !agentRe.MatchString(agent) {
		return fmt.Errorf("%w: agent name must match %s, got %q", ErrUsage, agentRe, agent)
	}
	return nil
}

// CheckNew validates the fields of an item to add.
func CheckNew(kind, title string) error {
	if !ValidKind(kind) {
		return fmt.Errorf("%w: kind must be %s, got %q", ErrUsage, strings.Join(kinds, " or "), kind)
	}
	return CheckTitle(title)
}

// CheckTitle validates an item title.
func CheckTitle(title string) error {
	if err := checkLine("title", strings.TrimSpace(title)); err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	return nil
}

// CheckReason validates the one-line reason a close requires.
func CheckReason(reason string) error {
	if err := checkLine("reason", strings.TrimSpace(reason)); err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	return nil
}

// CheckOwner validates a claim owner identifier.
func CheckOwner(owner string) error {
	if err := checkLine("owner", strings.TrimSpace(owner)); err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	return nil
}

// ParseID accepts digits only, so an id can never become a path.
func ParseID(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if !idRe.MatchString(s) || err != nil || n == 0 {
		return 0, fmt.Errorf("%w: id must be a positive number, got %q", ErrUsage, s)
	}
	return n, nil
}

type Ledger struct {
	dir string
	now func() time.Time
}

// Open returns the ledger of agent in the main checkout root, on the layout its skill lives in. The agent must exist as
// a skill.
func Open(root, agent string) (*Ledger, error) {
	if err := CheckAgent(agent); err != nil {
		return nil, err
	}
	lay, err := layout.ForAgent(root, agent)
	if err != nil {
		return nil, err
	}
	return &Ledger{dir: lay.Ledger(root, agent), now: time.Now}, nil
}

// OpenDir opens a ledger directory directly without requiring a matching agent skill file. Used by board and tooling
// aggregators that read every coordinator ledger under <state>/ledger/.
func OpenDir(dir string) *Ledger {
	return &Ledger{dir: dir, now: time.Now}
}

// PerTicketMarker is the file in an Agent's ledger directory that switches it from one mono ledger to one ledger per
// ticket, each in its own subdirectory.
const PerTicketMarker = "per-ticket"

// PerTicket reports whether the Agent keeps one ledger per ticket.
func (l *Ledger) PerTicket() bool {
	_, err := os.Stat(filepath.Join(l.dir, PerTicketMarker))
	return err == nil
}

// ConcurrentMarker is the file in an Agent's ledger directory that lets several items be in progress at once, for an
// Orchestrator that runs workers in parallel.
const ConcurrentMarker = "concurrent"

// Concurrent reports whether the Agent may have more than one item in progress.
func (l *Ledger) Concurrent() bool {
	_, err := os.Stat(filepath.Join(l.dir, ConcurrentMarker))
	return err == nil
}

// ForTicket returns the ledger of one ticket, kept in its own subdirectory of l.
func (l *Ledger) ForTicket(ticket string) (*Ledger, error) {
	if ticket == "" || filepath.Base(ticket) != ticket || strings.HasPrefix(ticket, ".") {
		return nil, fmt.Errorf("%w: ticket %q is not a directory name", ErrUsage, ticket)
	}
	return &Ledger{dir: filepath.Join(l.dir, ticket), now: l.now}, nil
}

func itemName(id int) string { return store.Name(id, ".md") }

// Dir is the directory holding the ledger's items and its handoff.
func (l *Ledger) Dir() string { return l.dir }

func (l *Ledger) Path(id int) string { return filepath.Join(l.dir, itemName(id)) }

// Add files a new open item and returns it with its path. The file appears complete or not at all: it is written to a
// temp file and hard-linked into place, and the link fails if a concurrent Add took the id first.
func (l *Ledger) Add(kind, title string) (Item, string, error) {
	if err := CheckNew(kind, title); err != nil {
		return Item{}, "", err
	}
	title = strings.TrimSpace(title)
	if err := os.MkdirAll(l.dir, 0o755); err != nil {
		return Item{}, "", err
	}
	for {
		ids, err := l.ids()
		if err != nil {
			return Item{}, "", err
		}
		next := 1
		if len(ids) > 0 {
			next = ids[len(ids)-1] + 1
		}
		it := Item{ID: next, Title: title, Kind: kind, Status: StatusOpen, Created: l.today(), Body: bodyTemplate}
		err = l.writeAtomic(it, os.Link)
		if !errors.Is(err, os.ErrExist) {
			if err != nil {
				return Item{}, "", err
			}
			return it, l.Path(next), nil
		}
		// A concurrent Add won the id, so retry. If the id is still not listed, something unlisted (such as 002.MD on
		// a case-insensitive disk) holds the name and retrying would spin forever.
		if ids, err = l.ids(); err != nil {
			return Item{}, "", err
		}
		if !slices.Contains(ids, next) {
			return Item{}, "", fmt.Errorf("%w: %s is taken by a file that is not a ledger item", ErrCorrupt, l.Path(next))
		}
	}
}

func (l *Ledger) today() string { return l.now().Format("2006-01-02") }

func (l *Ledger) ids() ([]int, error) { return store.IDs(l.dir, ".md") }

func (l *Ledger) Get(id int) (Item, error) {
	data, err := os.ReadFile(l.Path(id))
	if os.IsNotExist(err) {
		return Item{}, fmt.Errorf("%w: item %03d", ErrNotFound, id)
	}
	if err != nil {
		return Item{}, err
	}
	it, err := parse(data)
	if err != nil {
		return Item{}, fmt.Errorf("%s: %w", itemName(id), err)
	}
	if it.ID != id {
		return Item{}, fmt.Errorf("%w: %s has id %03d", ErrCorrupt, itemName(id), it.ID)
	}
	return it, nil
}

// List returns every item, in-progress first, then by id. It fails on any corrupt item or, unless the ledger is
// concurrent, on more than one item in progress, so a broken ledger is noticed on the next read instead of silently
// skipped.
func (l *Ledger) List() ([]Item, error) {
	ids, err := l.ids()
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(ids))
	active := 0
	for _, id := range ids {
		it, err := l.Get(id)
		if err != nil {
			return nil, err
		}
		if it.Status == StatusInProgress {
			active++
		}
		items = append(items, it)
	}
	if active > 1 && !l.Concurrent() {
		return nil, fmt.Errorf("%w: %d items in progress", ErrCorrupt, active)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].Status == StatusInProgress && items[j].Status != StatusInProgress
	})
	return items, nil
}

const (
	defaultLockTimeout = 10 * time.Second
	DefaultClaimTTL    = 30 * time.Minute
)

func (l *Ledger) lockLedger() (*store.FileLock, error) {
	return store.Lock(store.LockPath(l.dir, "ledger"), defaultLockTimeout)
}

func (l *Ledger) lockItem(id int) (*store.FileLock, error) {
	return store.Lock(store.LockPath(l.dir, fmt.Sprintf("item-%03d", id)), defaultLockTimeout)
}

// Start moves an open item to in-progress; the Agent may have only one unless its ledger is concurrent.
// Serialized with a short OS lock so parallel sessions never double-start the same item or violate the single-active rule.
func (l *Ledger) Start(id int) error {
	if !l.Concurrent() {
		ll, err := l.lockLedger()
		if err != nil {
			return err
		}
		defer ll.Release()
	}
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	return l.startLocked(id)
}

func (l *Ledger) startLocked(id int) error {
	items, err := l.List()
	if err != nil {
		return err
	}
	concurrent := l.Concurrent()
	var it *Item
	for i := range items {
		if items[i].ID == id {
			it = &items[i]
		} else if items[i].Status == StatusInProgress && !concurrent {
			return fmt.Errorf("%w: %03d is already in progress", ErrTransition, items[i].ID)
		}
	}
	if it == nil {
		return fmt.Errorf("%w: item %03d", ErrNotFound, id)
	}
	if it.Status != StatusOpen {
		return fmt.Errorf("%w: %03d is %s, start needs open", ErrTransition, id, it.Status)
	}
	it.Status = StatusInProgress
	return l.writeAtomic(*it, os.Rename)
}

// Claim grants or renews an expiring ownership claim on an open or in-progress item for owner. When startIfOpen is
// true and the item is open, it also transitions the item to in-progress atomically under lock.
func (l *Ledger) Claim(id int, owner string, ttl time.Duration, startIfOpen bool) (Item, error) {
	if err := CheckOwner(owner); err != nil {
		return Item{}, err
	}
	owner = strings.TrimSpace(owner)
	if ttl <= 0 {
		ttl = DefaultClaimTTL
	}
	if startIfOpen && !l.Concurrent() {
		ll, err := l.lockLedger()
		if err != nil {
			return Item{}, err
		}
		defer ll.Release()
	}
	il, err := l.lockItem(id)
	if err != nil {
		return Item{}, err
	}
	defer il.Release()

	it, err := l.Get(id)
	if err != nil {
		return Item{}, err
	}
	if it.Status == StatusClosed {
		return Item{}, fmt.Errorf("%w: %03d is closed and cannot be claimed", ErrTransition, id)
	}
	now := l.now().UTC()
	if it.IsClaimActive(now) && it.ClaimedBy != owner {
		return Item{}, fmt.Errorf("%w: %03d is claimed by %s until %s", ErrTransition, id, it.ClaimedBy, it.ClaimedUntil)
	}
	if startIfOpen && it.Status == StatusOpen {
		if !l.Concurrent() {
			items, err := l.List()
			if err != nil {
				return Item{}, err
			}
			for _, other := range items {
				if other.ID != id && other.Status == StatusInProgress {
					return Item{}, fmt.Errorf("%w: %03d is already in progress", ErrTransition, other.ID)
				}
			}
		}
		it.Status = StatusInProgress
	}
	it.ClaimedBy = owner
	it.ClaimedUntil = now.Add(ttl).Format(time.RFC3339)
	if err := l.writeAtomic(it, os.Rename); err != nil {
		return Item{}, err
	}
	return it, nil
}

// Release clears an item's claim. When owner is non-empty and force is false, releasing another owner's active claim
// fails with ErrTransition.
func (l *Ledger) Release(id int, owner string, force bool) (Item, error) {
	owner = strings.TrimSpace(owner)
	il, err := l.lockItem(id)
	if err != nil {
		return Item{}, err
	}
	defer il.Release()

	it, err := l.Get(id)
	if err != nil {
		return Item{}, err
	}
	if it.ClaimedBy == "" && it.ClaimedUntil == "" {
		return Item{}, fmt.Errorf("%w: %03d is not claimed", ErrTransition, id)
	}
	if !force && owner != "" && it.IsClaimActive(l.now().UTC()) && it.ClaimedBy != owner {
		return Item{}, fmt.Errorf("%w: %03d is claimed by %s, not %s", ErrTransition, id, it.ClaimedBy, owner)
	}
	it.ClaimedBy = ""
	it.ClaimedUntil = ""
	if err := l.writeAtomic(it, os.Rename); err != nil {
		return Item{}, err
	}
	return it, nil
}

func (l *Ledger) Close(id int, reason string) error {
	if err := CheckReason(reason); err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	if it.Status == StatusClosed {
		return fmt.Errorf("%w: %03d is already closed", ErrTransition, id)
	}
	it.Status, it.Closed, it.Reason = StatusClosed, l.today(), reason
	it.ClaimedBy, it.ClaimedUntil = "", ""
	return l.writeAtomic(it, os.Rename)
}

func (l *Ledger) Reopen(id int) error {
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	if it.Status == StatusOpen {
		return fmt.Errorf("%w: %03d is already open", ErrTransition, id)
	}
	it.Status, it.Closed, it.Reason = StatusOpen, "", ""
	it.ClaimedBy, it.ClaimedUntil = "", ""
	return l.writeAtomic(it, os.Rename)
}

// Retitle replaces an item's title in any status.
func (l *Ledger) Retitle(id int, title string) error {
	if err := CheckTitle(title); err != nil {
		return err
	}
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	it.Title = strings.TrimSpace(title)
	return l.writeAtomic(it, os.Rename)
}

var sectionHeadings = map[string]string{
	"goal":     "## Goal",
	"approach": "## Approach",
	"log":      "## Log",
	"outcome":  "## Outcome",
}

// NormalizeLF converts CRLF and bare CR to LF so body edits never corrupt ledger files on Windows.
func NormalizeLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// Log appends one bullet line under `## Log` (normalizing line endings to LF) without touching frontmatter.
func (l *Ledger) Log(id int, line string) error {
	clean := strings.TrimSpace(NormalizeLF(line))
	if clean == "" {
		return fmt.Errorf("%w: log line is empty", ErrUsage)
	}
	if strings.ContainsRune(clean, '\n') {
		return fmt.Errorf("%w: log line must be a single line", ErrUsage)
	}
	if !strings.HasPrefix(clean, "- ") {
		clean = "- " + clean
	}
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	it.Body = appendSectionLine(NormalizeLF(it.Body), "## Log", clean)
	return l.writeAtomic(it, os.Rename)
}

// SetSection replaces the contents of one standard body section (goal, approach, log, outcome) with LF-normalized text.
func (l *Ledger) SetSection(id int, section, content string) error {
	heading, ok := sectionHeadings[strings.ToLower(strings.TrimSpace(section))]
	if !ok {
		return fmt.Errorf("%w: unknown section %q (want goal, approach, log or outcome)", ErrUsage, section)
	}
	il, err := l.lockItem(id)
	if err != nil {
		return err
	}
	defer il.Release()
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	body := NormalizeLF(it.Body)
	normContent := strings.Trim(NormalizeLF(content), "\n")
	it.Body = replaceSection(body, heading, normContent)
	return l.writeAtomic(it, os.Rename)
}

// FixEOL scans all *.md files in the ledger directory (items and handoff.md) and atomically rewrites any file
// containing CR bytes to pure LF, returning the sorted list of repaired file paths.
func (l *Ledger) FixEOL() ([]string, error) {
	entries, err := os.ReadDir(l.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var fixed []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		p := filepath.Join(l.dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			return fixed, err
		}
		if !strings.ContainsRune(string(data), '\r') {
			continue
		}
		norm := []byte(NormalizeLF(string(data)))
		if err := store.Write(l.dir, e.Name(), norm, os.Rename); err != nil {
			return fixed, err
		}
		fixed = append(fixed, p)
	}
	sort.Strings(fixed)
	return fixed, nil
}

func findSectionBounds(body, heading string) (start, bodyStart, end int, found bool) {
	lines := strings.SplitAfter(body, "\n")
	offset := 0
	for i, ln := range lines {
		trimmed := strings.TrimRight(ln, "\n")
		if !found && trimmed == heading {
			found = true
			start = offset
			bodyStart = offset + len(ln)
		} else if found && strings.HasPrefix(trimmed, "## ") {
			return start, bodyStart, offset, true
		}
		offset += len(ln)
		if i == len(lines)-1 && found {
			return start, bodyStart, offset, true
		}
	}
	return 0, 0, 0, false
}

func appendSectionLine(body, heading, line string) string {
	_, bodyStart, end, found := findSectionBounds(body, heading)
	if !found {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		if body != "" && !strings.HasSuffix(body, "\n\n") {
			body += "\n"
		}
		return body + heading + "\n" + line + "\n"
	}
	existing := strings.TrimRight(body[bodyStart:end], "\n")
	var mid string
	if existing == "" {
		mid = line + "\n"
	} else {
		mid = existing + "\n" + line + "\n"
	}
	if end < len(body) {
		mid += "\n"
	}
	return body[:bodyStart] + mid + body[end:]
}

func replaceSection(body, heading, content string) string {
	_, bodyStart, end, found := findSectionBounds(body, heading)
	if !found {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		if body != "" && !strings.HasSuffix(body, "\n\n") {
			body += "\n"
		}
		if content == "" {
			return body + heading + "\n"
		}
		return body + heading + "\n" + content + "\n"
	}
	var mid string
	if content != "" {
		mid = content + "\n"
	}
	if end < len(body) {
		mid += "\n"
	}
	return body[:bodyStart] + mid + body[end:]
}

// writeAtomic places the item with place (os.Link to create, os.Rename to replace), so readers and crashes never see a
// partial item.
func (l *Ledger) writeAtomic(it Item, place func(oldpath, newpath string) error) error {
	return store.Write(l.dir, itemName(it.ID), it.render(), place)
}
