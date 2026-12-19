//go:build unix

package gotenbergcmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// startupFixture is registered only in the disposable child process.
type startupFixture struct{}

func (*startupFixture) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{ID: "startup_fixture", New: func() gotenberg.Module { return new(startupFixture) }}
}

func (*startupFixture) Start() error {
	// The service is already accepting work when a stop arrives before Start returns.
	return syscall.Kill(os.Getpid(), syscall.SIGTERM)
}

func (*startupFixture) Stop(context.Context) error {
	_, err := fmt.Fprintln(os.Stdout, "startup fixture drained")
	return err
}

func TestGracefulStopDuringStartup(t *testing.T) {
	if os.Getenv("GOOTRJBERG_TEST_STARTUP_CHILD") == "1" {
		os.Args = []string{os.Args[0], "--gotenberg-hide-banner", "--gotenberg-build-debug-data=false"}
		gotenberg.MustRegisterModule(new(startupFixture))
		Run()
		t.Fatal("Run returned without exiting")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, executable, "-test.run=^TestGracefulStopDuringStartup$")
	child.Env = append(os.Environ(), "GOOTRJBERG_TEST_STARTUP_CHILD=1", "OTEL_LOGS_EXPORTER=none", "OTEL_METRICS_EXPORTER=none", "OTEL_TRACES_EXPORTER=none")
	out, err := child.CombinedOutput()
	if err != nil || bytes.Count(out, []byte("startup fixture drained")) != 1 {
		t.Fatalf("graceful shutdown during startup: %v, %s", err, out)
	}
}
