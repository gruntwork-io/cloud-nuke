//go:build !windows

package clouddriver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// wrapped writes a script that starts a child that sleeps, holding the driver's output open, writes
// its process ID to the file the second result names, and then runs the stand-in in mode, lingering
// once its input closes.
func wrapped(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	script, pidFile := filepath.Join(dir, "driver"), filepath.Join(dir, "child.pid")
	body := "#!/bin/sh\nsleep 600 &\necho $! > '" + pidFile + "'\n" +
		"exec env " + driverEnv + "='" + mode + "' " + lingerEnv + "=1 '" + os.Args[0] + "'\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))
	return script, pidFile
}

// A driver whose configure fails, that does not exit once its input closes, and whose child holds its
// output open, is killed with its child, and Open returns. Meanwhile Open starts another target's
// driver at once.
func TestOpenDoesNotHangOnADriverWhoseChildHoldsItsOutput(t *testing.T) {
	defer func(stop, kill time.Duration) { refusedStopTimeout, killWait = stop, kill }(refusedStopTimeout, killWait)
	refusedStopTimeout, killWait = 2*time.Second, time.Second
	script, pidFile := wrapped(t, "refuse:internal")

	done := make(chan error, 1)
	go func() {
		_, err := Open(context.Background(), script, t.Name()+"/wrapped")
		done <- err
	}()
	// Let the wrapped driver answer configure and start stopping.
	time.Sleep(300 * time.Millisecond)

	began := time.Now()
	_, err := openWithin(t, context.Background(), useDriver(t, "answer"), t.Name()+"/other")
	require.NoError(t, err)
	require.Less(t, time.Since(began), time.Second, "another target's Open waited for the stopping driver")

	select {
	case err := <-done:
		var e *Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, "internal", e.Kind)
	case <-time.After(30 * time.Second):
		t.Fatal("Open did not return")
	}

	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}, 10*time.Second, 50*time.Millisecond, "the driver's child still runs")
}

// A driver that exits on its own while its child holds its output open still counts as exited, so a
// call to it fails rather than wait for an answer that never comes.
func TestADriverWhoseChildHoldsItsOutputStillExits(t *testing.T) {
	defer func(kill time.Duration) { killWait = kill }(killWait)
	killWait = time.Second
	script, _ := wrapped(t, "exit")
	c, err := openWithin(t, context.Background(), script, t.Name())
	require.NoError(t, err)
	select {
	case <-c.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the driver never counted as exited")
	}
	_, _, err = c.Get(context.Background(), []string{"driver/a"}, false)
	require.Error(t, err)
}
