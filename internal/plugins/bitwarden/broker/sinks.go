package broker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var defaultSinkTimeout = 60 * time.Second

// deliver puts one value into a declared sink. The value is never written to
// a log, an error, argv or any output that returns to the caller: a command
// sink's stdout and stderr are discarded, and only its exit code comes back.
func deliver(ctx context.Context, s *Sink, value, item string) (*int, error) {
	switch s.Kind {
	case "env", "stdin":
		return runSink(ctx, s, value, item)
	case "file":
		return nil, writeFileSink(s.Path, value)
	}
	return nil, fmt.Errorf("sink kind %q is not supported", s.Kind)
}

func runSink(ctx context.Context, s *Sink, value, item string) (*int, error) {
	d := defaultSinkTimeout
	if s.Timeout != "" {
		d, _ = time.ParseDuration(s.Timeout)
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	argv := make([]string, len(s.Command))
	for i, a := range s.Command {
		argv[i] = strings.ReplaceAll(a, "{item}", item)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if s.Kind == "env" {
		cmd.Env = append(cmd.Env, s.EnvVar+"="+value)
		cmd.Stdin = nil
	} else {
		cmd.Stdin = strings.NewReader(value)
	}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		return nil, fmt.Errorf("sink %s: could not run %s: %v", s.Name, argv[0], scrub(err, value))
	}
	if code != 0 {
		return &code, fmt.Errorf("sink %s: %s exited with code %d", s.Name, argv[0], code)
	}
	return &code, nil
}

// writeFileSink writes the value to exactly the declared path, mode 0600,
// through a temp file and rename. It refuses to follow a symlink at the path.
func writeFileSink(path, value string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("file sink %s is a symlink; refusing", path)
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".cog-vaultd-*")
	if err != nil {
		return fmt.Errorf("file sink: %v", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("file sink: %v", err)
	}
	if _, err := f.WriteString(value); err != nil {
		f.Close()
		return errors.New("file sink: write failed")
	}
	if err := f.Close(); err != nil {
		return errors.New("file sink: close failed")
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("file sink: %v", err)
	}
	return nil
}

// scrub removes a value from an error string, in case a library echoes it.
func scrub(err error, value string) string {
	s := err.Error()
	if value != "" {
		s = strings.ReplaceAll(s, value, "[redacted]")
	}
	return s
}
