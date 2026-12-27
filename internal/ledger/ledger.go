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

type Item struct {
	ID      int
	Title   string
	Kind    string
	Status  string
	Created string
	Closed  string
	Reason  string
	Body    string
}

const bodyTemplate = "## Goal\n\n## Approach\n\n## Log\n\n## Outcome\n"

func (it *Item) render() []byte {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "id: %03d\ntitle: %s\nkind: %s\nstatus: %s\ncreated: %s\n",
		it.ID, it.Title, it.Kind, it.Status, it.Created)
	if it.Closed != "" {
		fmt.Fprintf(&b, "closed: %s\nreason: %s\n", it.Closed, it.Reason)
	}
	b.WriteString("---\n")
	b.WriteString(it.Body)
	return []byte(b.String())
}

// parse is strict because the binary wrote the frontmatter: anything it would not have written is corruption.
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
	for _, line := range strings.Split(head, "\n") {
		k, v, ok := strings.Cut(line, ": ")
		if !ok {
			return Item{}, fmt.Errorf("%w: bad frontmatter line %q", ErrCorrupt, line)
		}
		if seen[k] {
			return Item{}, fmt.Errorf("%w: duplicate key %q", ErrCorrupt, k)
		}
		seen[k] = true
		if err := checkLine(k, v); err != nil {
			return Item{}, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		switch k {
		case "id":
			n, err := strconv.Atoi(v)
			if !idRe.MatchString(v) || err != nil {
				return Item{}, fmt.Errorf("%w: bad id %q", ErrCorrupt, v)
			}
			it.ID = n
		case "title":
			it.Title = v
		case "kind":
			it.Kind = v
		case "status":
			it.Status = v
		case "created":
			it.Created = v
		case "closed":
			it.Closed = v
		case "reason":
			it.Reason = v
		default:
			return Item{}, fmt.Errorf("%w: unknown key %q", ErrCorrupt, k)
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

// Start moves an open item to in-progress; the Agent may have only one unless its ledger is concurrent.
// ponytail: two sessions of one Agent can race past this check; add a lock file if that happens.
func (l *Ledger) Start(id int) error {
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

func (l *Ledger) Close(id int, reason string) error {
	if err := CheckReason(reason); err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	if it.Status == StatusClosed {
		return fmt.Errorf("%w: %03d is already closed", ErrTransition, id)
	}
	it.Status, it.Closed, it.Reason = StatusClosed, l.today(), reason
	return l.writeAtomic(it, os.Rename)
}

func (l *Ledger) Reopen(id int) error {
	it, err := l.Get(id)
	if err != nil {
		return err
	}
	if it.Status == StatusOpen {
		return fmt.Errorf("%w: %03d is already open", ErrTransition, id)
	}
	it.Status, it.Closed, it.Reason = StatusOpen, "", ""
	return l.writeAtomic(it, os.Rename)
}

// Retitle replaces an item's title in any status.
func (l *Ledger) Retitle(id int, title string) error {
	if err := CheckTitle(title); err != nil {
		return err
	}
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
