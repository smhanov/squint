package main

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildSquintBinary builds the executable package into a temporary
// directory, passing any extra go build flags (such as -ldflags or
// -buildvcs=false). The repository root is located from this source file
// so the tests do not depend on the process working directory (other
// tests chdir).
func buildSquintBinary(t *testing.T, buildFlags ...string) string {
	t.Helper()

	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not available in PATH")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test source file")
	}

	name := "squint"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)

	args := append([]string{"build", "-o", bin}, buildFlags...)
	args = append(args, ".")

	cmd := exec.Command(goTool, args...)
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return bin
}

// runSquintBinary executes bin and returns its streams and exit code.
func runSquintBinary(t *testing.T, bin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	cmd := exec.Command(bin, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	if err == nil {
		return out.String(), errOut.String(), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return out.String(), errOut.String(), exitErr.ExitCode()
	}
	t.Fatalf("running %s: %v", bin, err)
	return "", "", 0
}

// TestExecutableHelpVersionAndUsage checks the built binary's observable
// contract: help and version succeed, and a bad flag keeps the usage exit
// code with usage text on stderr and stdout left clean.
func TestExecutableHelpVersionAndUsage(t *testing.T) {
	// Without VCS stamping Go would otherwise embed a pseudo-version
	// derived from this checkout's git state, which hides the version
	// variable's "dev" default. Disabling stamping keeps this test focused
	// on the build-info fallback that shipped source builds use.
	bin := buildSquintBinary(t, "-buildvcs=false")

	t.Run("Help", func(t *testing.T) {
		stdout, stderr, code := runSquintBinary(t, bin, "--help")
		if code != exitOK {
			t.Errorf("exit code = %d, want %d", code, exitOK)
		}
		if !strings.Contains(stdout, "Usage:") {
			t.Errorf("stdout = %q, want usage text", stdout)
		}
		if stderr != "" {
			t.Errorf("stderr = %q, want empty", stderr)
		}
	})

	t.Run("VersionWithoutLdflags", func(t *testing.T) {
		stdout, stderr, code := runSquintBinary(t, bin, "--version")
		if code != exitOK {
			t.Errorf("exit code = %d, want %d", code, exitOK)
		}
		// An ordinary development build has no module version, so the
		// build-info fallback leaves the "dev" default in place.
		if want := "squint version dev\n"; stdout != want {
			t.Errorf("stdout = %q, want %q", stdout, want)
		}
		if stderr != "" {
			t.Errorf("stderr = %q, want empty", stderr)
		}
	})

	t.Run("BadFlag", func(t *testing.T) {
		stdout, stderr, code := runSquintBinary(t, bin, "--bogus")
		if code != exitUsage {
			t.Errorf("exit code = %d, want %d", code, exitUsage)
		}
		if stdout != "" {
			t.Errorf("stdout = %q, want empty", stdout)
		}
		if !strings.Contains(stderr, "bogus") {
			t.Errorf("stderr = %q, want it to mention the bad flag", stderr)
		}
		if !strings.Contains(stderr, "Usage") {
			t.Errorf("stderr = %q, want usage text", stderr)
		}
	})
}

// TestExecutableInjectedVersion verifies the linker path release builds
// rely on: -X main.version must reach the root package's version variable.
func TestExecutableInjectedVersion(t *testing.T) {
	const injected = "v9.8.7-test"
	bin := buildSquintBinary(t, "-ldflags", "-X main.version="+injected)

	stdout, stderr, code := runSquintBinary(t, bin, "--version")
	if code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	if want := "squint version " + injected + "\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
}
