package screend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	maxRecordingSeconds = 60
	maxRecordingBytes   = 15 << 20
)

type activeRecording struct {
	cmd       *exec.Cmd
	path      string
	startedAt time.Time
	done      chan struct{}
	cancel    context.CancelFunc

	// mu guards exited: once cmd.Wait has returned the PID may be reused,
	// so no signal is sent after that.
	mu     sync.Mutex
	exited bool
}

// signal sends sig to ffmpeg's process group unless ffmpeg has exited.
func (rec *activeRecording) signal(sig syscall.Signal) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.exited || rec.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-rec.cmd.Process.Pid, sig)
}

type Recorder struct {
	display string
	tempDir string
	width   int
	height  int

	mu     sync.Mutex
	active *activeRecording
}

func NewRecorder(display, tempDir string, width, height int) *Recorder {
	if display == "" {
		display = ":99"
	}
	if tempDir == "" {
		tempDir = "/tmp"
	}
	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 800
	}
	return &Recorder{display: display, tempDir: tempDir, width: width, height: height}
}

// IsRecording reports whether a recording is open. A recording that reached
// its cap stays open, holding its finished file, until Stop collects it.
func (r *Recorder) IsRecording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active != nil
}

func (r *Recorder) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != nil {
		return errors.New("recording already in progress")
	}
	tmpPath := filepath.Join(r.tempDir, fmt.Sprintf("meridian-rec-%d.webm", time.Now().UnixNano()))
	ctx, cancel := context.WithTimeout(context.Background(), (maxRecordingSeconds+2)*time.Second)
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin",
		"-y",
		"-f", "x11grab",
		"-video_size", fmt.Sprintf("%dx%d", r.width, r.height),
		"-framerate", "12",
		"-i", r.display+".0",
		"-t", fmt.Sprintf("%d", maxRecordingSeconds),
		"-c:v", "libvpx",
		"-deadline", "realtime",
		"-cpu-used", "5",
		"-b:v", "1M",
		"-fs", fmt.Sprintf("%d", maxRecordingBytes-64*1024),
		"-f", "webm",
		tmpPath,
	)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/screen", "DISPLAY=" + r.display}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("start ffmpeg recorder: %w", err)
	}
	rec := &activeRecording{
		cmd:       cmd,
		path:      tmpPath,
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		cancel:    cancel,
	}
	r.active = rec
	go func() {
		_ = cmd.Wait()
		rec.mu.Lock()
		rec.exited = true
		rec.mu.Unlock()
		close(rec.done)
	}()
	return nil
}

// Stop terminates ffmpeg cleanly so the WebM container trailer is flushed, reads
// the bounded WebM bytes, and deletes the temporary file immediately. A
// recording that already reached its cap is returned as recorded.
func (r *Recorder) Stop() (data []byte, durationMs int64, err error) {
	r.mu.Lock()
	rec := r.active
	r.active = nil
	r.mu.Unlock()
	if rec == nil {
		return nil, 0, errors.New("no active recording")
	}
	defer func() {
		rec.cancel()
		_ = os.Remove(rec.path)
	}()

	// SIGINT lets ffmpeg finalize WebM cues cleanly.
	rec.signal(syscall.SIGINT)
	select {
	case <-rec.done:
	case <-time.After(5 * time.Second):
		rec.signal(syscall.SIGKILL)
		<-rec.done
	}
	durationMs = time.Since(rec.startedAt).Milliseconds()
	if durationMs > maxRecordingSeconds*1000 {
		durationMs = maxRecordingSeconds * 1000
	}
	info, statErr := os.Stat(rec.path)
	if statErr != nil {
		return nil, 0, fmt.Errorf("read recording output: %w", statErr)
	}
	if info.Size() == 0 || info.Size() > maxRecordingBytes {
		return nil, 0, fmt.Errorf("recording size %d bytes outside bounds", info.Size())
	}
	raw, readErr := os.ReadFile(rec.path)
	if readErr != nil {
		return nil, 0, readErr
	}
	return raw, durationMs, nil
}

// Close kills an open recording, waits for ffmpeg to exit, and removes its file.
func (r *Recorder) Close() {
	r.mu.Lock()
	rec := r.active
	r.active = nil
	r.mu.Unlock()
	if rec == nil {
		return
	}
	rec.signal(syscall.SIGKILL)
	rec.cancel()
	select {
	case <-rec.done:
	case <-time.After(5 * time.Second):
	}
	_ = os.Remove(rec.path)
}
