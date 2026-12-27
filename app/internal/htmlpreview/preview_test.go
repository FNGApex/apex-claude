package htmlpreview

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInlineAndFile(t *testing.T) {
	var m Manager
	inline, err := m.Create(CreateRequest{ThreadID: "a", Title: "t", HTML: "<p>hi</p>", Width: 300, Height: 200})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(inline.ID, "prev-") || inline.Bytes != 9 || inline.CreatedAt.IsZero() ||
		inline.Sandbox != "allow-scripts" || inline.CSP == "" || inline.Width != 300 || inline.Height != 200 {
		t.Fatalf("meta = %+v", inline)
	}
	path := write(t, "page.HTM", "<b>file</b>")
	file, err := m.Create(CreateRequest{ThreadID: "b", FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	doc, err := m.RenderHTML(file.ID)
	if err != nil || !strings.Contains(doc, "&lt;b&gt;file&lt;/b&gt;") {
		t.Fatalf("snapshot lost: %v\n%s", err, doc)
	}
	if got, err := m.Get(inline.ID); err != nil || got != inline {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if got := m.List("b"); len(got) != 1 || got[0] != file {
		t.Fatalf("list = %+v", got)
	}
	if got := m.List(""); len(got) != 2 || got[0] != inline {
		t.Fatalf("list all = %+v", got)
	}
}

func TestCreateRejects(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "d.html"), 0o700); err != nil {
		t.Fatal(err)
	}
	good := write(t, "a.html", "x")
	var m Manager
	for name, req := range map[string]CreateRequest{
		"neither":         {},
		"both":            {HTML: "x", FilePath: good},
		"negative width":  {HTML: "x", Width: -1},
		"negative height": {HTML: "x", Height: -1},
		"wrong extension": {FilePath: write(t, "a.txt", "x")},
		"relative":        {FilePath: "a.html"},
		"unc":             {FilePath: `\\host\share\a.html`},
		"missing":         {FilePath: filepath.Join(dir, "no.html")},
		"directory":       {FilePath: filepath.Join(dir, "d.html")},
		"empty file":      {FilePath: write(t, "e.html", "")},
		"inline too big":  {HTML: strings.Repeat("x", MaxHTMLBytes+1)},
		"file too big":    {FilePath: write(t, "big.html", strings.Repeat("x", MaxHTMLBytes+1))},
	} {
		if _, err := m.Create(req); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if len(m.List("")) != 0 {
		t.Fatal("rejected preview was stored")
	}
	if _, err := m.Create(CreateRequest{HTML: strings.Repeat("x", MaxHTMLBytes)}); err != nil {
		t.Fatalf("exactly at the cap: %v", err)
	}
}

func TestSymlinkRejected(t *testing.T) {
	target := write(t, "secret.txt", "secret")
	link := filepath.Join(t.TempDir(), "link.html")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var m Manager
	if _, err := m.Create(CreateRequest{FilePath: link}); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestRenderSandboxAndCSP(t *testing.T) {
	var m Manager
	p, err := m.Create(CreateRequest{
		Title: `</title><script>alert(1)</script>`,
		HTML:  `"></iframe><script>fetch("https://example.com")</script>`,
	})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := m.RenderHTML(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	csp := `<meta http-equiv="Content-Security-Policy" content="` + CSP + `">`
	if !strings.Contains(doc, csp) || strings.Index(doc, csp) > strings.Index(doc, "<iframe") {
		t.Fatalf("CSP missing or late:\n%s", doc)
	}
	// Neither the title nor the body may break out of the sandboxed frame.
	if strings.Contains(doc, "<script") || strings.Count(doc, "</iframe>") != 1 ||
		!strings.Contains(doc, `sandbox="allow-scripts"`) || strings.Contains(doc, "allow-same-origin") {
		t.Fatalf("unsafe document:\n%s", doc)
	}
}

func TestFIFOAndDelete(t *testing.T) {
	var m Manager
	ids := []string{}
	for i := range MaxPreviews + 2 {
		p, err := m.Create(CreateRequest{HTML: strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	list := m.List("")
	if len(list) != MaxPreviews || list[0].ID != ids[2] {
		t.Fatalf("len %d, first %s", len(list), list[0].ID)
	}
	if _, err := m.RenderHTML(ids[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evicted: %v", err)
	}
	if err := m.Delete(ids[5]); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(ids[5]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
	if err := m.Delete(ids[5]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	if len(m.List("")) != MaxPreviews-1 {
		t.Fatal("wrong count after delete")
	}
}
