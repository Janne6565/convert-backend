package engine

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// command runs a tool in the sandbox and returns its standard output. If line is set it receives
// that output line by line instead.
func (r *run) command(line func(string), name string, args ...string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fail(Internal, "%v", err)
	}
	// Nothing of our own environment reaches the tool.
	cmd := exec.CommandContext(r.ctx, self, append([]string{SandboxCommand, r.Source, r.WorkDir, path}, args...)...)
	cmd.Dir = r.WorkDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + r.WorkDir, "TMPDIR=" + r.WorkDir, "XDG_CACHE_HOME=" + r.WorkDir,
		"LANG=C.UTF-8", "LC_ALL=C.UTF-8", "MAGICK_TMPDIR=" + r.WorkDir,
	}
	// A group of its own, because LibreOffice starts children that outlive it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	stdout, stderr := &capped{max: 1 << 20}, &capped{max: 64 << 10}
	cmd.Stderr = stderr
	var lines sync.WaitGroup
	if line == nil {
		cmd.Stdout = stdout
	} else {
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		lines.Go(func() {
			scan := bufio.NewScanner(pr)
			for scan.Scan() {
				line(scan.Text())
			}
			io.Copy(io.Discard, pr)
		})
		defer func() { pw.Close(); lines.Wait() }()
	}
	err = cmd.Run()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) && r.ctx.Err() == nil {
			return "", fail(Internal, "%s: %v", name, err)
		}
		return stdout.String(), classify(err, stderr.String()+"\n"+stdout.String())
	}
	return stdout.String(), nil
}

// capped keeps the end of what is written to it.
type capped struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	if len(c.buf) > 2*c.max {
		c.buf = append([]byte(nil), c.buf[len(c.buf)-c.max:]...)
	}
	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.ToValidUTF8(string(c.buf), "?")
}
