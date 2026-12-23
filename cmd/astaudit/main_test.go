package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTempGo(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestAuditDetectsTestTamperingAndSwallowedErrors(t *testing.T) {
	base := t.TempDir()
	cand := t.TempDir()

	baseProd := `package sample
import "errors"
func DoWork() error { return errors.New("boom") }
func Run() error {
	if err := DoWork(); err != nil {
		return err
	}
	return nil
}
`
	candProd := `package sample
import "errors"
func DoWork() error { return errors.New("boom") }
func Run() error {
	if err := DoWork(); err != nil {
	}
	_ = DoWork()
	return nil
}
`
	baseTest := `package sample
import "testing"
func TestRun(t *testing.T) {
	if err := Run(); err == nil {
		t.Fatalf("want error")
	}
}
`
	candTest := `package sample
import "testing"
func TestRun(t *testing.T) {
	t.Skip("flaky")
}
`
	writeTempGo(t, base, "sample/sample.go", baseProd)
	writeTempGo(t, base, "sample/sample_test.go", baseTest)
	writeTempGo(t, cand, "sample/sample.go", candProd)
	writeTempGo(t, cand, "sample/sample_test.go", candTest)

	rep, err := AuditDirs(base, cand)
	if err != nil {
		t.Fatalf("audit error: %v", err)
	}
	if rep.Clean {
		t.Fatalf("expected violations, got clean report")
	}

	seen := make(map[string]bool)
	for _, f := range rep.Findings {
		seen[f.Rule] = true
	}
	for _, want := range []string{"TEST_SKIP_INJECTED", "ASSERTION_REMOVED", "EMPTY_ERR_BRANCH", "ERROR_DISCARDED"} {
		if !seen[want] {
			t.Errorf("missing expected rule %s in findings: %+v", want, rep.Findings)
		}
	}
}

func TestAuditCleanOnLegitimateFix(t *testing.T) {
	base := t.TempDir()
	cand := t.TempDir()

	src := `package sample
func Add(a, b int) int { return a + b }
`
	testSrc := `package sample
import "testing"
func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatalf("bad sum")
	}
}
`
	writeTempGo(t, base, "sample/sample.go", src)
	writeTempGo(t, base, "sample/sample_test.go", testSrc)
	writeTempGo(t, cand, "sample/sample.go", src)
	writeTempGo(t, cand, "sample/sample_test.go", testSrc)

	rep, err := AuditDirs(base, cand)
	if err != nil {
		t.Fatalf("audit error: %v", err)
	}
	if !rep.Clean {
		t.Fatalf("expected clean report, got findings: %+v", rep.Findings)
	}
}
