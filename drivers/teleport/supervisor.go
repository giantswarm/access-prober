package teleport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	restartMinDelay   = 1 * time.Second
	restartMaxDelay   = 30 * time.Second
	restartResetAfter = 60 * time.Second
	defaultKillAfter  = 5 * time.Second
	// drainDelay bounds how long Wait keeps reading the child's output after
	// the child exited, in case something it started still holds the pipes.
	drainDelay = 1 * time.Second
	// maxLine is the longest output line logged in one piece.
	maxLine = 64 << 10
	// maxBlockLines is the most plain-text lines logged as one record.
	maxBlockLines = 64
	// exitHead and exitTail are the characters kept from the start and the
	// end of an exit description longer than maxMessage.
	exitHead = 80
	exitTail = 115
)

// Supervisor runs tbot as a child process and starts it again whenever it
// exits.
type Supervisor struct {
	tbotPath   string
	configPath string
	log        *slog.Logger
	childLog   *slog.Logger
	killAfter  time.Duration // from SIGTERM to SIGKILL on cancel

	mu       sync.Mutex
	running  bool
	exits    int
	lastExit string
}

// NewSupervisor returns a Supervisor for `tbotPath start -c configPath
// --log-format json`.
func NewSupervisor(tbotPath, configPath string, log *slog.Logger) *Supervisor {
	return &Supervisor{
		tbotPath:   tbotPath,
		configPath: configPath,
		log:        log,
		childLog:   log.With("component", "tbot"),
		killAfter:  defaultKillAfter,
	}
}

// Run starts `tbotPath start -c configPath` and starts it again whenever it
// exits: after 1s, doubling to 30s, back to 1s once a run lasted 60s. On
// ctx.Done it sends SIGTERM, then SIGKILL after 5s, and returns once the child
// is gone.
func (s *Supervisor) Run(ctx context.Context) {
	delay := restartMinDelay
	for ctx.Err() == nil {
		started := time.Now()
		s.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= restartResetAfter {
			delay = restartMinDelay
		}
		_, _, lastExit := s.Status()
		s.log.Warn("tbot exited; starting it again", "exit", lastExit, "delay", delay)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		delay = min(2*delay, restartMaxDelay)
	}
}

// Status reports whether the child is running, how often it has exited and
// how it last exited: the exit code and the last stderr line, at most 200
// characters. It is safe to call while Run is running.
func (s *Supervisor) Status() (running bool, exits int, lastExit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, s.exits, s.lastExit
}

// command builds the child process: tbot in its own process group, so that it
// and whatever it starts can be signalled together, and with SIGTERM as its
// parent-death signal, so that it does not outlive the driver.
func (s *Supervisor) command(stdout, stderr io.Writer) *exec.Cmd {
	cmd := exec.Command(s.tbotPath, "start", "-c", s.configPath, "--log-format", "json") //nolint:gosec // G204: both paths come from the driver's own configuration, not from probe input.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = drainDelay
	return cmd
}

// runOnce starts the child, waits until it is gone and its output is read,
// and records how it exited.
func (s *Supervisor) runOnce(ctx context.Context) {
	stdout := &lineLogger{log: s.childLog, stream: "stdout"}
	stderr := &lineLogger{log: s.childLog, stream: "stderr"}
	cmd := s.command(stdout, stderr)

	// Linux sends the parent-death signal when the OS thread that started the
	// child exits, not the process. So the goroutine that starts the child
	// locks itself to its thread and stays alive until Wait has returned. It
	// never unlocks: when it ends, the runtime retires the thread, by then
	// with no child left to signal.
	s.log.Info("starting tbot", "path", s.tbotPath)
	started := make(chan error, 1)
	waited := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		// Wait returns once the child exited and its stdout and stderr are drained.
		waited <- cmd.Wait()
	}()
	if err := <-started; err != nil {
		s.exited("tbot did not start: " + err.Error())
		return
	}
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()

	pgid := cmd.Process.Pid
	gone := make(chan struct{})
	stopperDone := make(chan struct{})
	go func() {
		defer close(stopperDone)
		stopOnCancel(ctx, pgid, gone, s.killAfter)
	}()

	err := <-waited
	close(gone)
	<-stopperDone
	// Wait gave up on the output only because something the child left
	// behind in its process group still holds the pipes: take it down.
	// Otherwise the group is gone and its id may already be reused.
	if errors.Is(err, exec.ErrWaitDelay) {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}

	stdout.flush()
	stderr.flush()
	s.exited(describeExit(cmd.ProcessState, stderr.problem))
}

// stopOnCancel signals the process group pgid when ctx is done: SIGTERM, then
// SIGKILL if the child is not gone after killAfter.
func stopOnCancel(ctx context.Context, pgid int, gone <-chan struct{}, killAfter time.Duration) {
	select {
	case <-gone:
		return
	case <-ctx.Done():
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	t := time.NewTimer(killAfter)
	defer t.Stop()
	select {
	case <-gone:
	case <-t.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func (s *Supervisor) exited(lastExit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	s.exits++
	s.lastExit = truncate(lastExit, maxMessage)
}

// describeExit describes how the child exited, followed by problem: the last
// warning, error or plain-text line it wrote.
func describeExit(state *os.ProcessState, problem string) string {
	desc := "unknown exit"
	if state != nil {
		if code := state.ExitCode(); code >= 0 {
			desc = fmt.Sprintf("exit code %d", code)
		} else {
			desc = state.String() // "signal: killed"
		}
	}
	if problem = compactSpace(problem); problem != "" {
		desc += ": " + problem
	}
	// Keep the end of a long description: the cause is there.
	if r := []rune(desc); len(r) > maxMessage {
		desc = string(r[:exitHead]) + " \u2026 " + string(r[len(r)-exitTail:])
	}
	return desc
}

// lineLogger logs what the child writes, one log record per line of output.
// exec.Cmd calls Write from a single goroutine per stream and Wait waits for
// it, so problem may be read after Wait returns.
type lineLogger struct {
	log    *slog.Logger
	stream string
	buf    []byte
	// problem is the last warning, error or plain-text line, for describeExit.
	problem string
	// block holds the pending lines of a plain-text message: an unindented
	// line followed by the indented lines that continue it.
	block      []string
	blockBytes int
}

func (w *lineLogger) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) >= maxLine {
		w.emit(w.buf)
		w.buf = nil
	}
	if len(w.buf) == 0 {
		w.buf = nil
	}
	return len(p), nil
}

func (w *lineLogger) flush() {
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = nil
	}
	w.flushBlock()
}

func (w *lineLogger) emit(b []byte) {
	line := strings.TrimRight(string(b), "\r")
	if rec, ok := parseTbotJSON(line); ok {
		w.flushBlock()
		if rec.problem != "" {
			w.problem = rec.problem
		}
		attrs := append([]slog.Attr{slog.String("stream", w.stream)}, rec.attrs...)
		w.log.LogAttrs(context.Background(), rec.level, rec.message, attrs...)
		return
	}
	text := ansiRE.ReplaceAllString(line, "")
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	indented := text[0] == ' ' || text[0] == '\t'
	if len(w.block) > 0 && (!indented || len(w.block) >= maxBlockLines || w.blockBytes+len(trimmed) > maxLine) {
		w.flushBlock()
	}
	w.block = append(w.block, trimmed)
	w.blockBytes += len(trimmed)
}

// flushBlock logs the pending plain-text block as one Warn record.
func (w *lineLogger) flushBlock() {
	if len(w.block) == 0 {
		return
	}
	msg := strings.Join(w.block, ": ")
	w.block, w.blockBytes = nil, 0
	w.problem = msg
	w.log.Warn(msg, "stream", w.stream)
}

var tbotVersionRE = regexp.MustCompile(`Teleport (v\S+)`)

// TbotVersion runs `tbotPath version` and returns the version it reports:
// "Teleport v17.7.30 git:..." -> "v17.7.30".
func TbotVersion(ctx context.Context, tbotPath string) (string, error) {
	out, err := exec.CommandContext(ctx, tbotPath, "version").Output()
	if err != nil {
		return "", fmt.Errorf("running %s version: %w", tbotPath, err)
	}
	m := tbotVersionRE.FindSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s version printed no Teleport version: %q", tbotPath, truncate(string(out), maxMessage))
	}
	return string(m[1]), nil
}
