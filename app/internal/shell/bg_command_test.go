package shell

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"apex/app/internal/acp/acptest"
	"apex/app/internal/mcpbroker"
	"apex/internal/config"
)

const bgHelperArg = "bg-helper"

// TestBgCommandHelper is the process the other tests run; see bgHelper. On its own it does nothing.
func TestBgCommandHelper(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 || args[0] != bgHelperArg {
		t.Skip("helper process")
	}
	time.AfterFunc(90*time.Second, func() { os.Exit(99) }) // never outlive a broken test for long
	for _, op := range args[1:] {
		name, arg, _ := strings.Cut(op, "=")
		switch name {
		case "out":
			fmt.Println(arg)
		case "err":
			fmt.Fprintln(os.Stderr, arg)
		case "hex":
			b, _ := hex.DecodeString(arg)
			_, _ = os.Stdout.Write(b)
		case "lines": // lines=N prints "line 1" to "line N"
			n, _ := strconv.Atoi(arg)
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, "line %d\n", i+1)
			}
			fmt.Print(b.String())
		case "env":
			fmt.Printf("%s=%s\n", arg, os.Getenv(arg))
		case "cwd":
			wd, _ := os.Getwd()
			fmt.Println("cwd=" + wd)
		case "wait": // until the file exists
			for {
				if _, err := os.Stat(arg); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		case "dial": // the connection lives as long as this process
			conn, err := net.Dial("tcp", arg)
			if err != nil {
				os.Exit(98)
			}
			defer conn.Close()
		case "child": // child=ADDR starts a grandchild that dials ADDR and hangs, holding our stdout
			cmd := exec.Command(os.Args[0], "-test.run=^TestBgCommandHelper$", "--", bgHelperArg, "dial="+arg, "hang")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Start(); err != nil {
				os.Exit(97)
			}
		case "hang":
			select {}
		case "exit":
			n, _ := strconv.Atoi(arg)
			os.Exit(n)
		}
	}
	os.Exit(0)
}

// bgHelper is a shell command line that runs ops in a helper process.
func bgHelper(ops ...string) string {
	words := append([]string{os.Args[0], "-test.run=^TestBgCommandHelper$", "--", bgHelperArg}, ops...)
	for i, w := range words {
		words[i] = "'" + w + "'"
	}
	line := strings.Join(words, " ")
	if runtime.GOOS == "windows" {
		return "& " + line
	}
	return line
}

// newBgTest is a manager with a disk store and one idle thread.
func newBgTest(t *testing.T) (*SessionManager, *recorder, string) {
	t.Helper()
	m, _, rec := newTestSessions(t)
	store := NewStateStore(t.TempDir())
	t.Cleanup(func() {
		m.Shutdown()
		store.Close()
	})
	m.AttachStore(store)
	return m, rec, idleBgThread(t, m)
}

func idleBgThread(t *testing.T, m *SessionManager) string {
	t.Helper()
	id := createThread(t, m, CreateThreadRequest{}).ThreadID
	waitThreadState(t, m, id, StateIdle)
	return id
}

func bgRun(t *testing.T, m *SessionManager, id string, args mcpbroker.RunBackgroundCommandArgs) mcpbroker.RunBackgroundCommandResult {
	t.Helper()
	res, err := m.RunBackgroundCommand(context.Background(), id, args)
	if err != nil {
		t.Fatalf("run %q: %v", args.Command, err)
	}
	return res
}

func bgStatus(t *testing.T, m *SessionManager, id, cmdID string) mcpbroker.BgCommandInfo {
	t.Helper()
	res, err := m.BgCommandStatus(context.Background(), id, mcpbroker.BgCommandStatusArgs{ID: cmdID})
	if err != nil {
		t.Fatal(err)
	}
	return res.(mcpbroker.BgCommandInfo)
}

func bgOutputOf(t *testing.T, m *SessionManager, id string, args mcpbroker.BgCommandOutputArgs) mcpbroker.BgCommandOutputResult {
	t.Helper()
	res, err := m.BgCommandOutput(context.Background(), id, args)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// waitBgSettled waits until the command finished and its wakes were delivered or suppressed.
func waitBgSettled(t *testing.T, m *SessionManager, id, cmdID string) mcpbroker.BgCommandInfo {
	t.Helper()
	c, err := m.bg.find(id, cmdID)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, cmdID+" settled", func() bool {
		m.bg.mu.Lock()
		defer m.bg.mu.Unlock()
		return c.settled
	})
	return bgStatus(t, m, id, cmdID)
}

// bgNotices counts the wake notices on a thread; it has as many turns only if no wake was lost.
func bgNotices(rec *recorder, id string) int {
	n := 0
	for _, ev := range rec.threadEvents(id) {
		if ev.Kind == EvSystem && strings.HasPrefix(ev.Message, "Background command ") {
			n++
		}
	}
	return n
}

func createFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustContain(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// bgProbe accepts one connection per helper process that dials it. The connection breaks when that process dies.
type bgProbe struct {
	addr  string
	conns chan net.Conn
}

func newBgProbe(t *testing.T) *bgProbe {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &bgProbe{addr: ln.Addr().String(), conns: make(chan net.Conn, 64)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.conns <- conn
		}
	}()
	return p
}

func (p *bgProbe) accept(t *testing.T) net.Conn {
	t.Helper()
	select {
	case conn := <-p.conns:
		t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(20 * time.Second):
		t.Fatal("helper process never dialled")
		return nil
	}
}

func assertProcessDies(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err := conn.Read(make([]byte, 1))
	if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
		t.Fatalf("process is still alive (read: %v)", err)
	}
}

func assertProcessLives(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	_, err := conn.Read(make([]byte, 1))
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("process died (read: %v)", err)
	}
}

func TestBgCommandReturnsWhileRunningAndWakesIdleOwner(t *testing.T) {
	m, rec, id := newBgTest(t)
	gate := filepath.Join(t.TempDir(), "gate")
	command := bgHelper("out=to-stdout", "err=to-stderr", "wait="+gate, "exit=7")
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: command, Label: "my\n build"})
	if res.Status != mcpbroker.BgStatusRunning || res.PID <= 0 || res.Label != "my build" || res.Command != command {
		t.Fatalf("result = %+v", res)
	}
	if _, err := time.Parse(time.RFC3339, res.StartedAt); err != nil {
		t.Error(err)
	}
	info := bgStatus(t, m, id, res.ID)
	if info.Status != mcpbroker.BgStatusRunning || info.ExitCode != nil || info.FinishedAt != "" {
		t.Fatalf("status while running = %+v", info)
	}
	if s, _ := m.Snapshot(id); s.State != StateIdle {
		t.Fatalf("owner is %s while the command runs", s.State)
	}

	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 1)
	info = waitBgSettled(t, m, id, res.ID)
	if info.Status != mcpbroker.BgStatusFailed || info.ExitCode == nil || *info.ExitCode != 7 || info.FinishedAt == "" {
		t.Fatalf("final status = %+v", info)
	}
	snap, _ := m.Snapshot(id)
	mustContain(t, allAgentText(snap), res.ID, "Label: my build", "Status: failed", "Exit code: 7", "Duration: ", res.LogPath,
		"to-stdout", "to-stderr", "untrusted command output", "BEGIN UNTRUSTED OUTPUT")
	if n := bgNotices(rec, id); n != 1 {
		t.Errorf("%d notices, want 1", n)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{res.LogPath: 0o600, filepath.Dir(res.LogPath): 0o700} {
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: %v, %v; want %v", path, fi.Mode(), err, want)
			}
		}
	}
	if want := filepath.Join(m.store.Dir(), "bg-commands", res.ID+".log"); res.LogPath != want {
		t.Errorf("logPath = %q, want %q", res.LogPath, want)
	}
}

func TestBgCommandWakeQueuesForBusyOwner(t *testing.T) {
	m, rec, id := newBgTest(t)
	gate := filepath.Join(t.TempDir(), "busy")
	if err := m.SendPrompt(id, acptest.PrefixWaitFile+gate+":busy-done"); err != nil {
		t.Fatal(err)
	}
	waitThreadState(t, m, id, StateRunning)
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("out=hi")})
	waitBgSettled(t, m, id, res.ID)
	if s, _ := m.Snapshot(id); s.State != StateRunning || strings.Contains(allAgentText(s), res.ID) {
		t.Fatalf("wake interrupted the turn: %s", s.State)
	}
	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 2)
	snap, _ := m.Snapshot(id)
	mustContain(t, allAgentText(snap), "busy-done", res.ID, "Status: exited", "Exit code: 0")
}

func TestBgCommandResumesReapedOwner(t *testing.T) {
	m, rec, id := newBgTest(t)
	gate := filepath.Join(t.TempDir(), "gate")
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("wait="+gate, "out=late")})
	waitUntil(t, "reaped", func() bool { return m.ReapIdle(time.Nanosecond) == 1 })
	waitThreadState(t, m, id, StateStopped)
	if info := bgStatus(t, m, id, res.ID); info.Status != mcpbroker.BgStatusRunning {
		t.Fatalf("idle reaping ended the command: %+v", info)
	}
	// The workspace directory is still in use although every thread is stopped.
	if _, err := m.BeginWorkspaceRelocation("w1"); !errors.Is(err, ErrWorkspaceInUse) {
		t.Errorf("BeginWorkspaceRelocation: %v", err)
	}
	if err := m.CheckWorkspaceRelocatable("w1"); !errors.Is(err, ErrWorkspaceInUse) {
		t.Errorf("CheckWorkspaceRelocatable: %v", err)
	}
	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 1)
	snap, _ := m.Snapshot(id)
	mustContain(t, allAgentText(snap), res.ID, "late", "Status: exited")
}

func TestBgCommandPatternWakesOnceBeforeExit(t *testing.T) {
	m, rec, id := newBgTest(t)
	gate := filepath.Join(t.TempDir(), "gate")
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{
		Command:         bgHelper("out=starting", "out=READY on port 1", "wait="+gate, "out=READY on port 2"),
		NotifyOnPattern: `^READY on port \d$`,
	})
	waitThreadTurns(t, m, rec, id, 1)
	info := bgStatus(t, m, id, res.ID)
	if info.Status != mcpbroker.BgStatusRunning || !info.PatternMatched {
		t.Fatalf("after the match: %+v", info)
	}
	snap, _ := m.Snapshot(id)
	mustContain(t, lastAgentChunk(snap), "matched notifyOnPattern", "starting\nREADY on port 1", "still running", "untrusted command output")

	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 2)
	waitBgSettled(t, m, id, res.ID)
	snap, _ = m.Snapshot(id)
	mustContain(t, lastAgentChunk(snap), "Background command finished", "Status: exited", "READY on port 2")
	if n := bgNotices(rec, id); n != 2 {
		t.Errorf("%d notices, want 2", n)
	}
}

func TestBgCommandPatternOnUnterminatedLastLineComesBeforeExit(t *testing.T) {
	m, rec, id := newBgTest(t)
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{
		Command: bgHelper("hex=" + hex.EncodeToString([]byte("done"))), NotifyOnPattern: "done"})
	waitThreadTurns(t, m, rec, id, 2)
	waitBgSettled(t, m, id, res.ID)
	var notices []string
	for _, ev := range rec.threadEvents(id) {
		if strings.HasPrefix(ev.Message, "Background command ") {
			notices = append(notices, ev.Message)
		}
	}
	if len(notices) != 2 || !strings.Contains(notices[0], "pattern") || !strings.Contains(notices[1], "finished") {
		t.Fatalf("notices = %q", notices)
	}
	snap, _ := m.Snapshot(id)
	if strings.Contains(allAgentText(snap), "still running") {
		t.Error("the pattern wake calls an ended command running")
	}
}

func TestBgCommandNotifyOnExitFalseIsSilent(t *testing.T) {
	m, rec, id := newBgTest(t)
	quiet := false
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("out=x"), NotifyOnExit: &quiet})
	if info := waitBgSettled(t, m, id, res.ID); info.Status != mcpbroker.BgStatusExited || info.Tail != "x" {
		t.Fatalf("info = %+v", info)
	}
	if s, _ := m.Snapshot(id); s.State != StateIdle || bgNotices(rec, id) != 0 {
		t.Fatalf("owner was notified (state %s)", s.State)
	}
}

func TestBgCommandOutputPaging(t *testing.T) {
	m, _, id := newBgTest(t)
	gate := filepath.Join(t.TempDir(), "gate")
	text := "aé€😀b\nzwei\ndrei\n"
	quiet := false
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{
		Command: bgHelper("hex="+hex.EncodeToString([]byte(text+"\xe2\x82")), "wait="+gate, "hex=ac0a"), NotifyOnExit: &quiet})
	partial := int64(len(text)) + 2
	waitUntil(t, "output", func() bool {
		return bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID}).TotalBytes == partial
	})

	readAll := func(maxBytes int, end int64) string {
		var b strings.Builder
		offset := int64(0)
		for offset < end {
			page := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, OffsetBytes: &offset, MaxBytes: maxBytes})
			if page.OffsetBytes != offset || page.NextOffsetBytes != offset+int64(len(page.Output)) || page.Output == "" {
				t.Fatalf("page at %d = %+v", offset, page)
			}
			if strings.Contains(page.Output, "\uFFFD") || !utf8.ValidString(page.Output) {
				t.Fatalf("split rune at %d: %q", offset, page.Output)
			}
			if page.Truncated != (page.NextOffsetBytes < page.TotalBytes) {
				t.Fatalf("truncated at %d: %+v", offset, page)
			}
			b.WriteString(page.Output)
			offset = page.NextOffsetBytes
		}
		return b.String()
	}
	// The incomplete rune at the end is held back while the command runs.
	end := int64(len(text))
	if got := readAll(5, end); got != text {
		t.Fatalf("while running = %q", got)
	}
	if page := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, OffsetBytes: &end}); page.Output != "" || page.NextOffsetBytes != end {
		t.Fatalf("incomplete rune: %+v", page)
	}
	one := 1
	tail := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, TailLines: &one})
	if tail.Output != "" || tail.NextOffsetBytes != end {
		t.Fatalf("tail with an incomplete rune: %+v", tail)
	}

	createFile(t, gate)
	waitBgSettled(t, m, id, res.ID)
	text += "€\n"
	total := int64(len(text))
	for _, maxBytes := range []int{1, 4, 5, 7, 0, 1 << 30} {
		if got := readAll(maxBytes, total); got != text {
			t.Fatalf("maxBytes %d = %q", maxBytes, got)
		}
	}
	two := 2
	tail = bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, TailLines: &two})
	if tail.Output != "drei\n€\n" || tail.OffsetBytes != total-9 || tail.NextOffsetBytes != total || tail.Truncated {
		t.Fatalf("tail = %+v", tail)
	}
	past := total + 100
	if page := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, OffsetBytes: &past}); page.Output != "" || page.NextOffsetBytes != total || page.Truncated {
		t.Fatalf("past the end: %+v", page)
	}

	negative, negative64, zero64 := -1, int64(-1), int64(0)
	for name, args := range map[string]mcpbroker.BgCommandOutputArgs{
		"offset": {OffsetBytes: &negative64}, "max": {MaxBytes: -1}, "tail": {TailLines: &negative},
		"both": {OffsetBytes: &zero64, TailLines: &two},
	} {
		args.ID = res.ID
		if _, err := m.BgCommandOutput(context.Background(), id, args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := m.BgCommandStatus(context.Background(), id, mcpbroker.BgCommandStatusArgs{TailLines: &negative}); err == nil {
		t.Error("status accepted negative tailLines")
	}
}

func TestBgCommandLogCap(t *testing.T) {
	m, rec, id := newBgTest(t)
	m.bg.logLimit = 1000
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("lines=5000", "out=the end")})
	waitThreadTurns(t, m, rec, id, 1)
	info := waitBgSettled(t, m, id, res.ID)
	mustContain(t, info.Tail, "line 5000\nthe end")
	if fi, err := os.Stat(res.LogPath); err != nil || fi.Size() != 1000 {
		t.Errorf("log: %v, %v", fi, err)
	}
	page := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID})
	if !page.LogCapped || page.TotalBytes != 1000 || len(page.Output) != 1000 || page.Truncated {
		t.Errorf("page = %+v", page)
	}
	two := 2
	tail := bgOutputOf(t, m, id, mcpbroker.BgCommandOutputArgs{ID: res.ID, TailLines: &two})
	if tail.Output != "line 5000\nthe end\n" || !tail.LogCapped {
		t.Errorf("tail = %+v", tail)
	}
	snap, _ := m.Snapshot(id)
	mustContain(t, allAgentText(snap), "the end")
}

func TestBgCommandOutputBounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	open := func(limit int64, pattern string) *bgOutput {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		o := &bgOutput{path: path, file: f, limit: limit}
		if pattern != "" {
			o.pattern = regexp.MustCompile(pattern)
		}
		t.Cleanup(func() { o.finish() })
		return o
	}

	// Output without newlines: the line buffer and the tail stay bounded, and a match across two pieces is found.
	o := open(bgLogLimit, "needle")
	chunk := []byte(strings.Repeat("x", 32<<10))
	for range 40 {
		if o.write(chunk) != nil {
			t.Fatal("matched filler")
		}
		if len(o.line) > bgLineLimit || len(o.tail) > 2*bgTailLimit {
			t.Fatalf("line %d, tail %d bytes", len(o.line), len(o.tail))
		}
	}
	if o.write(append(chunk[:len(chunk)-3:len(chunk)-3], "nee"...)) != nil {
		t.Fatal("matched half a needle")
	}
	match := o.write([]byte("dle" + strings.Repeat("y", 40<<10)))
	if match == nil || !strings.Contains(match.line, "needle") || len(match.line) > bgMatchedLimit+16 {
		t.Fatalf("match = %+v", match)
	}
	if o.write([]byte("needle\n")) != nil {
		t.Fatal("matched twice")
	}
	if tail := o.tailLines(1000, bgOutputMax); len(tail.data) != bgTailLimit || !tail.cut {
		t.Fatalf("tail: %d bytes, cut %v", len(tail.data), tail.cut)
	}
	o.finish()

	// The cap does not cut a rune in half.
	o = open(4, "")
	o.write([]byte("ab€d"))
	if size, capped, _ := o.stat(); size != 2 || !capped {
		t.Fatalf("size %d, capped %v", size, capped)
	}
	// A cut tail starts at a rune.
	if tail := o.tailLines(1, 3); string(tail.data) != "d" || !tail.cut {
		t.Fatalf("tail = %+v", tail)
	}
	o.finish()
	if o.write([]byte("late")) != nil || string(o.tail) != "ab€d" {
		t.Fatal("write after finish")
	}
}

func TestBgCommandStopKillsTreeSilently(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			m, rec, id := newBgTest(t)
			probe := newBgProbe(t)
			res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("child="+probe.addr, "hang")})
			grandchild := probe.accept(t)
			assertProcessLives(t, grandchild)

			got, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: res.ID, Force: force})
			if err != nil || got.ID != res.ID || got.Status != mcpbroker.BgStatusStopped {
				t.Fatalf("stop = %+v, %v", got, err)
			}
			assertProcessDies(t, grandchild)
			waitBgSettled(t, m, id, res.ID)
			again, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: res.ID})
			if err != nil || again.Status != got.Status || again.DurationMs != got.DurationMs {
				t.Fatalf("second stop = %+v, %v", again, err)
			}
			if s, _ := m.Snapshot(id); s.State != StateIdle || bgNotices(rec, id) != 0 {
				t.Fatalf("stop woke the owner (state %s)", s.State)
			}
		})
	}
}

func TestBgCommandStopGracePeriod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no graceful stop on Windows")
	}
	m, _, id := newBgTest(t)
	for _, tc := range []struct {
		name, command string
		force         bool
		exitCode      int
		atLeast       time.Duration
		atMost        time.Duration
	}{
		{"handled", "trap 'echo bye; exit 5' TERM; echo up; while :; do sleep 0.02; done", false, 5, 0, bgStopGrace},
		{"ignored", "trap '' TERM; echo up; while :; do sleep 0.02; done", false, 137, bgStopGrace, time.Minute},
		{"forced", "trap '' TERM; echo up; while :; do sleep 0.02; done", true, 137, 0, bgStopGrace},
		// The shell dies at once; its child still gets the time to clean up.
		{"child", "(trap 'sleep 0.3; echo cleaned; exit' TERM; echo up; while :; do sleep 0.02; done) & wait", false, 143, 0, bgStopGrace},
	} {
		res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: tc.command})
		waitUntil(t, "up", func() bool { return bgStatus(t, m, id, res.ID).Tail == "up" })
		start := time.Now()
		got, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: res.ID, Force: tc.force})
		took := time.Since(start)
		if err != nil || got.Status != mcpbroker.BgStatusStopped || got.ExitCode == nil || *got.ExitCode != tc.exitCode {
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
		if took < tc.atLeast || took > tc.atMost {
			t.Errorf("%s: took %v", tc.name, took)
		}
		tail := bgStatus(t, m, id, res.ID).Tail
		if tc.name == "handled" && !strings.Contains(tail, "bye") || tc.name == "child" && !strings.Contains(tail, "cleaned") {
			t.Errorf("%s: tail %q", tc.name, tail)
		}
	}
}

func TestBgCommandStopKeepsRealFinalStatus(t *testing.T) {
	m, rec, id := newBgTest(t)
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("exit=3")})
	waitThreadTurns(t, m, rec, id, 1)
	got, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: res.ID})
	if err != nil || got.Status != mcpbroker.BgStatusFailed || got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("stop = %+v, %v", got, err)
	}
}

// An exit and a stop at the same moment agree on one status, and the owner is woken exactly when the exit won.
func TestBgCommandStopRacingExit(t *testing.T) {
	m, rec, id := newBgTest(t)
	wakes := 0
	for i := range 8 {
		gate := filepath.Join(t.TempDir(), "gate")
		res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("out=up", "wait="+gate)})
		waitUntil(t, "up", func() bool { return bgStatus(t, m, id, res.ID).Tail == "up" })
		createFile(t, gate)
		time.Sleep(time.Duration(i*4) * time.Millisecond)
		got, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: res.ID, Force: true})
		if err != nil {
			t.Fatal(err)
		}
		info := waitBgSettled(t, m, id, res.ID)
		if info.Status != got.Status {
			t.Fatalf("stop said %s, status says %s", got.Status, info.Status)
		}
		if got.Status != mcpbroker.BgStatusStopped {
			wakes++
		}
		if n := bgNotices(rec, id); n != wakes {
			t.Fatalf("round %d (%s): %d wakes, want %d", i, got.Status, n, wakes)
		}
	}
}

func TestBgCommandEndsWithItsShell(t *testing.T) {
	m, rec, id := newBgTest(t)
	probe := newBgProbe(t)
	gate := filepath.Join(t.TempDir(), "gate")
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("child="+probe.addr, "wait="+gate, "exit=0")})
	grandchild := probe.accept(t)
	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 1) // although the grandchild held the output pipe
	if info := bgStatus(t, m, id, res.ID); info.Status != mcpbroker.BgStatusExited {
		t.Fatalf("info = %+v", info)
	}
	assertProcessDies(t, grandchild)
}

func TestBgCommandTimeout(t *testing.T) {
	m, rec, id := newBgTest(t)
	probe := newBgProbe(t)
	res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("dial="+probe.addr, "hang"), TimeoutSeconds: 4})
	conn := probe.accept(t)
	waitThreadTurns(t, m, rec, id, 1)
	info := waitBgSettled(t, m, id, res.ID)
	if info.Status != mcpbroker.BgStatusTimedOut || info.DurationMs < 4000 {
		t.Fatalf("info = %+v", info)
	}
	assertProcessDies(t, conn)
	snap, _ := m.Snapshot(id)
	mustContain(t, allAgentText(snap), "Status: timed_out", res.ID)
}

func TestBgCommandThreadIsolation(t *testing.T) {
	m, _, owner := newBgTest(t)
	other := idleBgThread(t, m)
	res := bgRun(t, m, owner, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("hang")})
	ctx := context.Background()
	calls := map[string]func(id string) error{
		"status": func(id string) error {
			_, err := m.BgCommandStatus(ctx, other, mcpbroker.BgCommandStatusArgs{ID: id})
			return err
		},
		"output": func(id string) error {
			_, err := m.BgCommandOutput(ctx, other, mcpbroker.BgCommandOutputArgs{ID: id})
			return err
		},
		"stop": func(id string) error {
			_, err := m.BgCommandStop(ctx, other, mcpbroker.BgCommandStopArgs{ID: id})
			return err
		},
	}
	for name, call := range calls {
		foreign, unknown := call(res.ID), call("bg-0000")
		if !errors.Is(foreign, errBgNotFound) || !errors.Is(unknown, errBgNotFound) {
			t.Fatalf("%s: foreign %v, unknown %v", name, foreign, unknown)
		}
		if strings.ReplaceAll(foreign.Error(), res.ID, "ID") != strings.ReplaceAll(unknown.Error(), "bg-0000", "ID") {
			t.Errorf("%s tells a foreign id apart: %q, %q", name, foreign, unknown)
		}
	}
	list := func(id string) []mcpbroker.BgCommandInfo {
		got, err := m.BgCommandStatus(ctx, id, mcpbroker.BgCommandStatusArgs{})
		if err != nil {
			t.Fatal(err)
		}
		return got.(mcpbroker.BgCommandList).Tasks
	}
	if got := list(other); got == nil || len(got) != 0 {
		t.Errorf("other thread lists %+v", got)
	}
	if got := list(owner); len(got) != 1 || got[0].ID != res.ID || got[0].Status != mcpbroker.BgStatusRunning {
		t.Errorf("owner lists %+v", got)
	}
}

// refuseBgSpawns fails the test for every process started and returns a check that no log was made either.
func refuseBgSpawns(t *testing.T, m *SessionManager) {
	t.Helper()
	m.bg.afterSpawn = func(pid int) { t.Errorf("spawned process %d", pid) }
	t.Cleanup(func() {
		if m.bg.logDir != "" {
			t.Errorf("made a log directory %s", m.bg.logDir)
		}
	})
}

func TestBgCommandFailsFast(t *testing.T) {
	m, _, id := newBgTest(t)
	refuseBgSpawns(t, m)
	file := filepath.Join(t.TempDir(), "file")
	createFile(t, file)
	for name, args := range map[string]mcpbroker.RunBackgroundCommandArgs{
		"empty command":    {Command: " \n"},
		"bad pattern":      {Command: "echo x", NotifyOnPattern: "("},
		"negative timeout": {Command: "echo x", TimeoutSeconds: -1},
		"long timeout":     {Command: "echo x", TimeoutSeconds: 86401},
		"missing cwd":      {Command: "echo x", Cwd: "no/such/dir"},
		"file cwd":         {Command: "echo x", Cwd: file},
		"outside cwd":      {Command: "echo x", Cwd: t.TempDir()},
		"relative escape":  {Command: "echo x", Cwd: ".."},
	} {
		if res, err := m.RunBackgroundCommand(context.Background(), id, args); err == nil {
			t.Errorf("%s: started %+v", name, res)
		}
	}
	if _, err := m.BgCommandOutput(context.Background(), id, mcpbroker.BgCommandOutputArgs{ID: "  "}); err == nil {
		t.Error("output accepted empty id")
	}
	if _, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: "  "}); err == nil {
		t.Error("stop accepted empty id")
	}
	if _, err := m.RunBackgroundCommand(context.Background(), "t99", mcpbroker.RunBackgroundCommandArgs{Command: "echo x"}); !errors.Is(err, ErrUnknownThread) {
		t.Errorf("unknown caller: %v", err)
	}
	if err := m.StopThread(id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RunBackgroundCommand(context.Background(), id, mcpbroker.RunBackgroundCommandArgs{Command: "echo x"}); !errors.Is(err, ErrNoSession) {
		t.Errorf("stopped caller: %v", err)
	}
}

func TestBgCommandRejectsSandboxedAndRemoteCallers(t *testing.T) {
	args := mcpbroker.RunBackgroundCommandArgs{Command: "echo x"}
	t.Run("thread", func(t *testing.T) {
		m, _, id := newBgTest(t)
		refuseBgSpawns(t, m)
		th, _ := m.get(id)
		for _, set := range []func(){
			func() { th.sandboxMode = config.SandboxWorkspace },
			func() { th.sandboxMode, th.envTarget = "", config.EnvVM },
		} {
			th.mu.Lock()
			set()
			th.mu.Unlock()
			if _, err := m.RunBackgroundCommand(context.Background(), id, args); err == nil || !strings.Contains(err.Error(), "sandboxed or non-local") {
				t.Errorf("mode %q, target %q: %v", th.sandboxMode, th.envTarget, err)
			}
		}
	})
	t.Run("workspace config", func(t *testing.T) {
		m, _, id := newBgTest(t)
		refuseBgSpawns(t, m)
		roots, err := m.workspaces.roots("w1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.Save(roots[0], &config.Config{
			Version: config.CurrentVersion,
			Environment: config.EnvironmentConfig{Target: config.EnvLocal,
				Sandbox: &config.SandboxConfig{Mode: config.SandboxWorkspace}},
		}, false); err != nil {
			t.Fatal(err)
		}
		if _, err := m.RunBackgroundCommand(context.Background(), id, args); err == nil || !strings.Contains(err.Error(), "sandboxed or non-local") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("remote", func(t *testing.T) {
		m, _, _ := newHostedTest(t)
		refuseBgSpawns(t, m)
		id := attachHosted(t, m, false).ThreadID
		if _, err := m.RunBackgroundCommand(context.Background(), id, args); !errors.Is(err, errRemoteUnsupported) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestBgCommandConcurrencyCap(t *testing.T) {
	m, _, id := newBgTest(t)
	var spawned atomic.Int32
	m.bg.afterSpawn = func(int) { spawned.Add(1) }
	const calls = maxBgRunning + 6
	errs := make(chan error, calls)
	var wg sync.WaitGroup
	for range calls {
		wg.Go(func() {
			_, err := m.RunBackgroundCommand(context.Background(), id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("hang")})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	refused := 0
	for err := range errs {
		if errors.Is(err, errBgTooMany) {
			refused++
		} else if err != nil {
			t.Error(err)
		}
	}
	if refused != calls-maxBgRunning || spawned.Load() != maxBgRunning {
		t.Fatalf("refused %d, spawned %d", refused, spawned.Load())
	}
	// The cap is per thread, and a stopped command frees its slot.
	other := idleBgThread(t, m)
	bgRun(t, m, other, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("hang")})
	first := m.bg.visible(id)[0].id
	if _, err := m.BgCommandStop(context.Background(), id, mcpbroker.BgCommandStopArgs{ID: first, Force: true}); err != nil {
		t.Fatal(err)
	}
	bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("hang")})
}

func TestBgCommandEvictsOldestFinished(t *testing.T) {
	m := NewSessionManager(&recorder{}, NewWorkspaceRegistry(&recorder{}))
	t.Cleanup(m.Shutdown)
	b := &m.bg
	var cmds []*bgCommand
	for i := range maxBgFinished + 2 {
		c := &bgCommand{id: fmt.Sprintf("bg-%d", i), threadID: "t1", done: make(chan struct{}), proc: &bgProcess{}}
		if err := b.reserve(c, 0); err != nil {
			t.Fatal(err)
		}
		out, err := b.openLog("", c.id, nil)
		if err != nil {
			t.Fatal(err)
		}
		out.finish()
		c.out = out
		close(c.done)
		b.settle(c)
		cmds = append(cmds, c)
	}
	if n := len(b.visible("t1")); n != maxBgFinished {
		t.Fatalf("%d kept", n)
	}
	for i, c := range cmds {
		_, err := os.Stat(c.out.path)
		if _, ferr := b.find("t1", c.id); (err == nil) != (i >= 2) || (ferr == nil) != (i >= 2) {
			t.Errorf("command %d: log %v, record %v", i, err, ferr)
		}
	}
	dir := b.logDir
	m.Shutdown()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("temporary log directory survived: %v", err)
	}
}

func TestBgCommandEnvAndCwd(t *testing.T) {
	secrets := []string{"APEX_SWARM_TOKEN", "APEX_REMOTE_TOKEN", "APEXCODE_FUTURE_SECRET", "ANTHROPIC_API_KEY", "CLAUDE_CODE_SESSION_ID"}
	for _, name := range secrets {
		t.Setenv(name, "leaked")
	}
	t.Setenv("BG_TEST_KEEP", "kept")
	m, _, id := newBgTest(t)
	th, _ := m.get(id)
	sub := filepath.Join(th.cwd, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	ops := []string{"cwd", "env=BG_TEST_KEEP"}
	for _, name := range secrets {
		ops = append(ops, "env="+name)
	}
	quiet := false
	for req, want := range map[string]string{"": th.cwd, "sub": sub, sub: sub} {
		res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper(ops...), Cwd: req, NotifyOnExit: &quiet})
		tail := waitBgSettled(t, m, id, res.ID).Tail
		mustContain(t, tail, "BG_TEST_KEEP=kept", "ANTHROPIC_API_KEY=")
		if strings.Contains(tail, "leaked") {
			t.Errorf("leaked secrets:\n%s", tail)
		}
		line, _, _ := strings.Cut(strings.TrimPrefix(tail, "cwd="), "\n")
		got, _ := os.Stat(line)
		wantInfo, _ := os.Stat(want)
		if got == nil || !os.SameFile(got, wantInfo) {
			t.Errorf("cwd %q ran in %q, want %q", req, line, want)
		}
	}
}

// The thread's own cwd may lie outside the workspace roots; it must not fall back to the root.
func TestBgCommandCwdOutsideWorkspaceRoots(t *testing.T) {
	m, _, id := newBgTest(t)
	th, _ := m.get(id)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	roots, _ := m.workspaces.roots("w1")
	for req, want := range map[string]string{"": dir, "sub": filepath.Join(dir, "sub"), roots[0]: roots[0]} {
		got, err := m.resolveBgCwd(th.workspaceID, dir, req)
		if err != nil {
			t.Errorf("%q: %v", req, err)
			continue
		}
		a, _ := os.Stat(got)
		b, _ := os.Stat(want)
		if !os.SameFile(a, b) {
			t.Errorf("%q = %q, want %q", req, got, want)
		}
	}
	if got, err := m.resolveBgCwd(th.workspaceID, dir, t.TempDir()); err == nil {
		t.Errorf("accepted %q", got)
	}
}

func TestBgCommandEndsWithItsThread(t *testing.T) {
	for name, end := range map[string]func(m *SessionManager, id string) error{
		"stop":      (*SessionManager).StopThread,
		"archive":   (*SessionManager).ArchiveThread,
		"close":     (*SessionManager).CloseThread,
		"workspace": func(m *SessionManager, _ string) error { m.StopWorkspaceThreads("w1"); return nil },
		"shutdown":  func(m *SessionManager, _ string) error { m.Shutdown(); m.Shutdown(); return nil },
	} {
		for _, reaped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reaped=%v", name, reaped), func(t *testing.T) {
				m, rec, id := newBgTest(t)
				probe := newBgProbe(t)
				res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("child="+probe.addr, "hang")})
				grandchild := probe.accept(t)
				if reaped {
					waitUntil(t, "reaped", func() bool { return m.ReapIdle(time.Nanosecond) == 1 })
				}
				c, err := m.bg.find(id, res.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := end(m, id); err != nil {
					t.Fatal(err)
				}
				if !c.isDone() {
					t.Error("returned before the command was gone")
				}
				assertProcessDies(t, grandchild)
				waitUntil(t, "settled", func() bool {
					m.bg.mu.Lock()
					defer m.bg.mu.Unlock()
					return c.settled
				})
				if n := bgNotices(rec, id); n != 0 {
					t.Errorf("%d wakes", n)
				}
				_, statErr := os.Stat(res.LogPath)
				_, findErr := m.bg.find(id, res.ID)
				if gone := name == "close"; os.IsNotExist(statErr) != gone || (findErr != nil) != gone {
					t.Errorf("log: %v, record: %v", statErr, findErr)
				}
				if name != "close" {
					if s, _ := m.Snapshot(id); s.State != StateStopped {
						t.Errorf("thread is %s", s.State)
					}
				}
			})
		}
	}
}

// A start in flight while its thread ends must not leave a process, a record or a log.
func TestBgCommandStartRacingThreadEnd(t *testing.T) {
	for name, end := range map[string]func(m *SessionManager, id string) error{
		"stop":     (*SessionManager).StopThread,
		"close":    (*SessionManager).CloseThread,
		"shutdown": func(m *SessionManager, _ string) error { m.Shutdown(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			m, rec, id := newBgTest(t)
			probe := newBgProbe(t)
			spawned, resume := make(chan struct{}), make(chan struct{})
			m.bg.afterSpawn = func(int) {
				close(spawned)
				<-resume
			}
			runErr := make(chan error, 1)
			go func() {
				_, err := m.RunBackgroundCommand(context.Background(), id, mcpbroker.RunBackgroundCommandArgs{Command: bgHelper("dial="+probe.addr, "hang")})
				runErr <- err
			}()
			<-spawned
			conn := probe.accept(t) // the process runs, the manager does not know it yet
			m.bg.mu.Lock()
			c := m.bg.threads[id].cmds[0]
			m.bg.mu.Unlock()
			endErr := make(chan error, 1)
			go func() { endErr <- end(m, id) }()
			waitUntil(t, "end requested", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.muted
			})
			close(resume)
			if err := <-runErr; !errors.Is(err, errBgThreadEnded) {
				t.Errorf("run: %v", err)
			}
			if err := <-endErr; err != nil {
				t.Error(err)
			}
			assertProcessDies(t, conn)
			if n := bgNotices(rec, id); n != 0 {
				t.Errorf("%d wakes", n)
			}
		})
	}

	// The thread ended between the epoch read and the reservation.
	m, _, id := newBgTest(t)
	refuseBgSpawns(t, m)
	th, _ := m.get(id)
	epoch := m.bg.epoch(id)
	c, err := m.newBgCommand(th, mcpbroker.RunBackgroundCommandArgs{Command: "echo x"})
	if err != nil {
		t.Fatal(err)
	}
	release := m.bg.endThreads(false, id)
	if err := m.startBgCommand(c, "w1", m.bg.epoch(id)); !errors.Is(err, errBgThreadEnded) {
		t.Errorf("while ending: %v", err)
	}
	during := m.bg.epoch(id)
	release()
	for _, e := range []int{epoch, during} {
		if err := m.startBgCommand(c, "w1", e); !errors.Is(err, errBgThreadEnded) {
			t.Errorf("epoch %d: %v", e, err)
		}
	}
	m.Shutdown()
	if err := m.startBgCommand(c, "w1", m.bg.epoch(id)); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("after shutdown: %v", err)
	}
}

func TestBgCommandRefusedDuringRelocation(t *testing.T) {
	m, _, id := newBgTest(t)
	refuseBgSpawns(t, m)
	m.regMu.Lock()
	m.relocating["w1"] = true
	m.regMu.Unlock()
	if _, err := m.RunBackgroundCommand(context.Background(), id, mcpbroker.RunBackgroundCommandArgs{Command: "echo x"}); !errors.Is(err, ErrWorkspaceInUse) {
		t.Fatalf("err = %v", err)
	}
	if m.bg.active(id) {
		t.Fatal("refused start kept its slot")
	}
}

func TestBgCommandRemovesStaleLogs(t *testing.T) {
	dir := t.TempDir()
	old, fresh, foreign := filepath.Join(dir, "bg-1.log"), filepath.Join(dir, "bg-2.log"), filepath.Join(dir, "x.log")
	for _, p := range []string{old, fresh, foreign} {
		createFile(t, p)
	}
	past := time.Now().Add(-bgLogMaxAge - time.Hour)
	_ = os.Chtimes(old, past, past)
	_ = os.Chtimes(foreign, past, past)
	removeStaleBgLogs(dir)
	for p, want := range map[string]bool{old: false, fresh: true, foreign: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestBgCommandShellExitCodesAndUTF8(t *testing.T) {
	m, _, id := newBgTest(t)
	quiet := false

	type exitCase struct {
		name       string
		command    string
		wantStatus string
		wantCode   int
		wantOut    string
	}
	var cases []exitCase
	if runtime.GOOS == "windows" {
		cases = []exitCase{
			{name: "explicit_exit_7", command: "exit 7", wantStatus: mcpbroker.BgStatusFailed, wantCode: 7},
			{name: "explicit_exit_0", command: "exit 0", wantStatus: mcpbroker.BgStatusExited, wantCode: 0},
			{name: "native_exit_7", command: bgHelper("exit=7"), wantStatus: mcpbroker.BgStatusFailed, wantCode: 7},
			{name: "native_exit_42_with_comment", command: bgHelper("exit=42") + " # trailing comment", wantStatus: mcpbroker.BgStatusFailed, wantCode: 42},
			{name: "native_7_then_ok", command: bgHelper("exit=7") + "; Write-Output 'recovered'", wantStatus: mcpbroker.BgStatusExited, wantCode: 0, wantOut: "recovered"},
			{name: "cmdlet_error", command: "Write-Error 'cmdlet-boom'", wantStatus: mcpbroker.BgStatusFailed, wantCode: 1, wantOut: "cmdlet-boom"},
			{name: "native_0_then_cmdlet_error", command: bgHelper("exit=0") + "; Write-Error 'after-zero'", wantStatus: mcpbroker.BgStatusFailed, wantCode: 1, wantOut: "after-zero"},
			{name: "throw_error", command: "throw 'throw-boom'", wantStatus: mcpbroker.BgStatusFailed, wantCode: 1, wantOut: "throw-boom"},
			{name: "utf8_stdout_and_stderr", command: "Write-Output 'out: aé€😀'; [Console]::Error.WriteLine('err: aé€😀')", wantStatus: mcpbroker.BgStatusExited, wantCode: 0, wantOut: "out: aé€😀\nerr: aé€😀"},
		}
	} else {
		cases = []exitCase{
			{name: "explicit_exit_7", command: "exit 7", wantStatus: mcpbroker.BgStatusFailed, wantCode: 7},
			{name: "explicit_exit_0", command: "exit 0", wantStatus: mcpbroker.BgStatusExited, wantCode: 0},
			{name: "native_exit_7", command: bgHelper("exit=7"), wantStatus: mcpbroker.BgStatusFailed, wantCode: 7},
			{name: "native_7_then_ok", command: bgHelper("exit=7") + "; echo recovered", wantStatus: mcpbroker.BgStatusExited, wantCode: 0, wantOut: "recovered"},
			{name: "shell_false", command: "false", wantStatus: mcpbroker.BgStatusFailed, wantCode: 1},
			{name: "utf8_stdout_and_stderr", command: "printf 'out: aé€😀\\n'; printf 'err: aé€😀\\n' >&2", wantStatus: mcpbroker.BgStatusExited, wantCode: 0, wantOut: "out: aé€😀\nerr: aé€😀"},
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := bgRun(t, m, id, mcpbroker.RunBackgroundCommandArgs{Command: tc.command, NotifyOnExit: &quiet})
			info := waitBgSettled(t, m, id, res.ID)
			if info.Status != tc.wantStatus || info.ExitCode == nil || *info.ExitCode != tc.wantCode {
				t.Fatalf("status=%q exitCode=%v, want status=%q exitCode=%d (tail=%q)", info.Status, info.ExitCode, tc.wantStatus, tc.wantCode, info.Tail)
			}
			if tc.wantOut != "" {
				if strings.Contains(info.Tail, "\uFFFD") || !strings.Contains(info.Tail, tc.wantOut) {
					t.Fatalf("tail = %q, want substring %q without replacement chars", info.Tail, tc.wantOut)
				}
			}
		})
	}
}

func TestBgCommandOverRealHTTPMCP(t *testing.T) {
	m, _, rec := newTestSessions(t)
	store := NewStateStore(t.TempDir())
	t.Cleanup(func() {
		m.Shutdown()
		store.Close()
	})
	m.AttachStore(store)
	if err := m.StartMCPBroker(); err != nil {
		t.Fatal(err)
	}
	id := idleBgThread(t, m)

	gate := filepath.Join(t.TempDir(), "gate")
	cmd := bgHelper("out=mcp-ready", "wait="+gate, "exit=7")

	// Turn 1: agent calls run_background_command over real localhost Streamable HTTP MCP.
	if err := m.SendPrompt(id, mcpPrompt(mcpbroker.ToolRunBackgroundCommand, map[string]any{
		"command":         cmd,
		"label":           "mcp-e2e",
		"notifyOnPattern": "mcp-ready",
	})); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 1)
	snap1, _ := m.Snapshot(id)
	runRes, isErr := decodeMCPToolText[mcpbroker.RunBackgroundCommandResult](t, lastAgentChunk(snap1))
	if isErr || runRes.ID == "" || runRes.Status != mcpbroker.BgStatusRunning {
		t.Fatalf("run_background_command over MCP: isErr=%v res=%+v raw=%s", isErr, runRes, lastAgentChunk(snap1))
	}

	// Turn 2: reactive notifyOnPattern wake arrives automatically while command is still running.
	waitThreadTurns(t, m, rec, id, 2)
	snap2, _ := m.Snapshot(id)
	mustContain(t, lastAgentChunk(snap2), "matched notifyOnPattern", "mcp-ready", runRes.ID)

	// Turn 3: agent queries bg_command_status over HTTP MCP.
	if err := m.SendPrompt(id, mcpPrompt(mcpbroker.ToolBgCommandStatus, map[string]any{"id": runRes.ID})); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 3)
	snap3, _ := m.Snapshot(id)
	stRes, isErr := decodeMCPToolText[mcpbroker.BgCommandInfo](t, lastAgentChunk(snap3))
	if isErr || stRes.ID != runRes.ID || stRes.Status != mcpbroker.BgStatusRunning || !stRes.PatternMatched {
		t.Fatalf("bg_command_status over MCP: isErr=%v res=%+v", isErr, stRes)
	}

	// Turn 4: release gate -> reactive exit wake delivers exact exit code 7.
	createFile(t, gate)
	waitThreadTurns(t, m, rec, id, 4)
	waitBgSettled(t, m, id, runRes.ID)
	snap4, _ := m.Snapshot(id)
	mustContain(t, lastAgentChunk(snap4), "Background command finished", "Status: failed", "Exit code: 7", runRes.ID)

	// Turn 5: agent reads bg_command_output over HTTP MCP.
	if err := m.SendPrompt(id, mcpPrompt(mcpbroker.ToolBgCommandOutput, map[string]any{"id": runRes.ID, "offsetBytes": 0})); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 5)
	snap5, _ := m.Snapshot(id)
	outRes, isErr := decodeMCPToolText[mcpbroker.BgCommandOutputResult](t, lastAgentChunk(snap5))
	if isErr || outRes.ID != runRes.ID || outRes.Status != mcpbroker.BgStatusFailed || !strings.Contains(outRes.Output, "mcp-ready") {
		t.Fatalf("bg_command_output over MCP: isErr=%v res=%+v", isErr, outRes)
	}

	// Turn 6 & 7: start a hanging command and stop it over HTTP MCP (suppressing exit wake).
	if err := m.SendPrompt(id, mcpPrompt(mcpbroker.ToolRunBackgroundCommand, map[string]any{
		"command": bgHelper("hang"),
		"label":   "mcp-stop-me",
	})); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 6)
	snap6, _ := m.Snapshot(id)
	hangRes, isErr := decodeMCPToolText[mcpbroker.RunBackgroundCommandResult](t, lastAgentChunk(snap6))
	if isErr || hangRes.ID == "" {
		t.Fatalf("start hang over MCP: isErr=%v res=%+v", isErr, hangRes)
	}
	if err := m.SendPrompt(id, mcpPrompt(mcpbroker.ToolBgCommandStop, map[string]any{"id": hangRes.ID, "force": true})); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 7)
	snap7, _ := m.Snapshot(id)
	stopRes, isErr := decodeMCPToolText[mcpbroker.BgCommandStopResult](t, lastAgentChunk(snap7))
	if isErr || stopRes.ID != hangRes.ID || stopRes.Status != mcpbroker.BgStatusStopped {
		t.Fatalf("bg_command_stop over MCP: isErr=%v res=%+v", isErr, stopRes)
	}
	waitBgSettled(t, m, id, hangRes.ID)
	if n := bgNotices(rec, id); n != 2 {
		t.Errorf("got %d bg notices, want 2 (1 pattern + 1 exit, 0 for stopped command)", n)
	}
}
