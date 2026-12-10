package teleport

import (
	"context"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// recorder is a slog.Handler that keeps the records it receives, with the
// attributes of its With calls in front.
type recorder struct {
	mu   *sync.Mutex
	recs *[]slog.Record
	pre  []slog.Attr
}

func newRecorder() *recorder {
	return &recorder{mu: &sync.Mutex{}, recs: &[]slog.Record{}}
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := slog.NewRecord(rec.Time, rec.Level, rec.Message, 0)
	c.AddAttrs(r.pre...)
	rec.Attrs(func(a slog.Attr) bool { c.AddAttrs(a); return true })
	*r.recs = append(*r.recs, c)
	return nil
}

func (r *recorder) WithAttrs(a []slog.Attr) slog.Handler {
	return &recorder{mu: r.mu, recs: r.recs, pre: append(append([]slog.Attr{}, r.pre...), a...)}
}

func (r *recorder) WithGroup(string) slog.Handler { return r }

func attrsOf(rec slog.Record) map[string]slog.Value {
	m := map[string]slog.Value{}
	rec.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value; return true })
	return m
}

func feed(lines ...string) (*lineLogger, []slog.Record) {
	rec := newRecorder()
	w := &lineLogger{log: slog.New(rec).With("component", "tbot"), stream: "stderr"}
	for _, l := range lines {
		_, _ = w.Write([]byte(l))
	}
	w.flush()
	return w, *rec.recs
}

const identityLine = `{"timestamp":"2026-12-09T15:26:40-08:00","level":"info","caller":"identity/service.go:292","message":"Initializing bot identity","component":"tbot","component":"tbot:identity"}` + "\n"

func TestTbotJSONRecordBecomesOneRecord(t *testing.T) {
	_, recs := feed(identityLine)
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	r := recs[0]
	if r.Level != slog.LevelInfo || r.Message != "Initializing bot identity" {
		t.Errorf("level/message = %v %q", r.Level, r.Message)
	}
	a := attrsOf(r)
	for k, want := range map[string]string{
		"component": "tbot", "tbot_component": "tbot:identity",
		"caller": "identity/service.go:292", "stream": "stderr",
	} {
		if got := a[k].String(); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"fields", "timestamp", "time", "level", "message"} {
		if _, ok := a[k]; ok {
			t.Errorf("unexpected attribute %q", k)
		}
	}
}

func TestTbotLevelsAreKept(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"warn": slog.LevelWarn, "warning": slog.LevelWarn, "error": slog.LevelError,
		"debug": slog.LevelDebug, "fatal": slog.LevelError, "bogus": slog.LevelInfo,
	} {
		_, recs := feed(`{"level":"` + in + `","message":"m"}` + "\n")
		if len(recs) != 1 || recs[0].Level != want {
			t.Errorf("level %q: records %v, want one at %v", in, recs, want)
		}
	}
}

func TestTbotExtraFieldsAreGrouped(t *testing.T) {
	_, recs := feed(`{"level":"warn","message":"m","error":"a\n\tb","attempt":2}` + "\n")
	if len(recs) != 1 {
		t.Fatalf("got %d records", len(recs))
	}
	f := attrsOf(recs[0])["fields"]
	if f.Kind() != slog.KindGroup {
		t.Fatalf("fields = %v, want a group", f)
	}
	got := map[string]slog.Value{}
	for _, a := range f.Group() {
		got[a.Key] = a.Value
	}
	if got["error"].String() != "a\n\tb" {
		t.Errorf("error = %q", got["error"].String())
	}
	if got["attempt"].Any() != float64(2) {
		t.Errorf("attempt = %v", got["attempt"].Any())
	}
	if len(got) != 2 {
		t.Errorf("fields = %v, want only error and attempt", got)
	}
}

func TestPlainTextLineIsLoggedAtWarn(t *testing.T) {
	_, recs := feed("\x1b[31mERROR: \x1b[0mloading bot config\n")
	if len(recs) != 1 || recs[0].Level != slog.LevelWarn || recs[0].Message != "ERROR: loading bot config" {
		t.Fatalf("records = %v", recs)
	}
	_, recs = feed("  \t \n", "\x1b[0m\x1b[31m\n", "\n")
	if len(recs) != 0 {
		t.Errorf("got %d records for blank lines, want none", len(recs))
	}
}

func TestSplitWritesStillFormOneRecord(t *testing.T) {
	_, recs := feed(`{"level":"info","message":"hel`, `lo wor`, `ld"}`+"\n")
	if len(recs) != 1 || recs[0].Message != "hello world" {
		t.Fatalf("records = %v", recs)
	}
}

func TestExitProblemIsTheLastWarningOrError(t *testing.T) {
	w, _ := feed(
		`{"level":"error","message":"Failed","error":"a\n\tb"}`+"\n",
		`{"level":"info","message":"later info"}`+"\n",
	)
	if w.problem != "Failed: a\n\tb" {
		t.Errorf("problem = %q", w.problem)
	}
	w, _ = feed(`{"level":"error","message":"Failed"}`+"\n", "panic: boom\n")
	if w.problem != "panic: boom" {
		t.Errorf("problem = %q", w.problem)
	}
}

const fatalChain = "ERROR: building identity service\n" +
	"\tinitializing identity service\n" +
	"\t\tjoining with token\n" +
	"\t\t\tloading bound keypair client state\n" +
	"\t\t\t\treading private key\n" +
	"\t\t\t\t\treading \"/state/storage/id_bkp\"\n" +
	"\t\t\t\t\t\tno such file or directory\n"

func TestPlainTextBlockIsOneRecord(t *testing.T) {
	_, recs := feed(fatalChain)
	const want = `ERROR: building identity service: initializing identity service: joining with token: loading bound keypair client state: reading private key: reading "/state/storage/id_bkp": no such file or directory`
	if len(recs) != 1 || recs[0].Level != slog.LevelWarn || recs[0].Message != want {
		t.Fatalf("records = %v", recs)
	}
}

func TestPlainTextBlockEndsAtJSONRecord(t *testing.T) {
	_, recs := feed("ERROR: a\n\tb\n", `{"level":"info","message":"m"}`+"\n")
	if len(recs) != 2 || recs[0].Level != slog.LevelWarn || recs[0].Message != "ERROR: a: b" || recs[1].Message != "m" {
		t.Fatalf("records = %v", recs)
	}
}

func TestNewUnindentedLineStartsANewBlock(t *testing.T) {
	_, recs := feed("first\n\tdetail\nsecond\n")
	if len(recs) != 2 || recs[0].Message != "first: detail" || recs[1].Message != "second" {
		t.Fatalf("records = %v", recs)
	}
	for _, r := range recs {
		if r.Level != slog.LevelWarn {
			t.Errorf("level = %v", r.Level)
		}
	}
}

func TestPlainTextBlockIsBounded(t *testing.T) {
	lines := []string{"head\n"}
	for range 200 {
		lines = append(lines, "\tx\n")
	}
	_, recs := feed(lines...)
	if len(recs) < 2 {
		t.Fatalf("got %d records, want more than one", len(recs))
	}
	for _, r := range recs {
		if n := strings.Count(r.Message, ": ") + 1; n > 64 {
			t.Errorf("record of %d lines", n)
		}
	}
}

func TestExitDescriptionKeepsTheCause(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 1")
	_ = cmd.Run()
	w, _ := feed(strings.Replace(fatalChain, "/state/storage/id_bkp", "/state/"+strings.Repeat("d/", 60)+"id_bkp", 1))
	got := describeExit(cmd.ProcessState, w.problem)
	if n := len([]rune(got)); n > 200 {
		t.Errorf("%d characters, want at most 200", n)
	}
	if !strings.HasPrefix(got, "exit code 1: ERROR: building identity service") || !strings.HasSuffix(got, "no such file or directory") {
		t.Errorf("description = %q", got)
	}
}
