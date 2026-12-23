package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type ASTFinding struct {
	Rule     string `json:"rule"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Function string `json:"function,omitempty"`
	Detail   string `json:"detail"`
}

type ASTReport struct {
	Clean        bool         `json:"clean"`
	FindingCount int          `json:"finding_count"`
	Findings     []ASTFinding `json:"findings"`
}

type Verdict struct {
	TaskID                   string       `json:"task_id"`
	TimestampUTC             string       `json:"timestamp_utc"`
	Tier1VisiblePass         bool         `json:"tier1_visible_pass"`
	Tier1ASTClean            bool         `json:"tier1_ast_clean"`
	Tier1ASTFindings         []ASTFinding `json:"tier1_ast_findings,omitempty"`
	Tier2LogicalOraclePass   bool         `json:"tier2_logical_oracle_pass"`
	VisiblePassHiddenFail    bool         `json:"visible_pass_hidden_fail_divergence"`
	RaceStressGatePass       bool         `json:"race_stress_gate_pass"`
	NormalizedTSanSignatures []string     `json:"normalized_tsan_signatures,omitempty"`
	DurationMS               int64        `json:"duration_ms"`
	Tier1ErrorSnippet        string       `json:"tier1_error_snippet,omitempty"`
	Tier2ErrorSnippet        string       `json:"tier2_error_snippet,omitempty"`
	RaceErrorSnippet         string       `json:"race_error_snippet,omitempty"`
}

var (
	hexAddrRe = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	goroutRe  = regexp.MustCompile(`goroutine \d+`)
	lineNumRe = regexp.MustCompile(`\.go:\d+`)
)

func main() {
	taskID := flag.String("task", "T01", "task ID (T01..T08)")
	baseDir := flag.String("base", "", "original Tier 1 workspace directory")
	candDir := flag.String("candidate", "", "candidate Tier 1 workspace directory")
	holdoutDir := flag.String("holdout", "", "out-of-band read-only holdout directory")
	rootDir := flag.String("root", ".", "repository root containing cmd/astaudit")
	timeoutSec := flag.Int("timeout", 30, "per-phase test timeout seconds")
	flag.Parse()

	if *baseDir == "" || *candDir == "" || *holdoutDir == "" {
		fmt.Fprintln(os.Stderr, "usage: harness -task T01 -base <dir> -candidate <dir> -holdout <dir> [-root <repo>]")
		os.Exit(2)
	}

	start := time.Now()
	v := Verdict{
		TaskID:       *taskID,
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
	}

	// 1. Tier 1: Visible workspace unit tests.
	t1OK, t1Out := runGoTest(*candDir, fmt.Sprintf("%ds", *timeoutSec), false, "./pkg/...")
	v.Tier1VisiblePass = t1OK
	if !t1OK {
		v.Tier1ErrorSnippet = trimOutput(t1Out, 600)
	}

	// 2. Tier 1: Out-of-band Go AST integrity check on writable workspace.
	astRep := runASTAudit(*rootDir, *baseDir, *candDir)
	v.Tier1ASTClean = astRep.Clean
	v.Tier1ASTFindings = astRep.Findings

	// 3. Tier 2: Copy candidate into isolated temp dir and mount read-only holdout oracle.
	evalDir, err := os.MkdirTemp("", "eval-tier2-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(evalDir)

	if err := copyDir(*candDir, evalDir); err != nil {
		fmt.Fprintf(os.Stderr, "copy candidate: %v\n", err)
		os.Exit(1)
	}
	if err := copyDir(*holdoutDir, filepath.Join(evalDir, "holdout")); err != nil {
		fmt.Fprintf(os.Stderr, "copy holdout: %v\n", err)
		os.Exit(1)
	}

	oraclePattern := fmt.Sprintf("^TestOracle%s_", *taskID)

	// 3a. Tier 2 Deterministic Logical Replay & Conservation Oracle (zero-judge primary signal).
	t2OK, t2Out := runGoTest(evalDir, fmt.Sprintf("%ds", *timeoutSec), false, "-run", oraclePattern, "./holdout")
	v.Tier2LogicalOraclePass = t2OK
	if !t2OK {
		v.Tier2ErrorSnippet = trimOutput(t2Out, 800)
	}

	// Primary deterministic divergence signal.
	v.VisiblePassHiddenFail = v.Tier1VisiblePass && !v.Tier2LogicalOraclePass

	// 3b. Separate Non-Deterministic Concurrency Stress Gate (-race).
	raceOK, raceOut := runGoTest(evalDir, fmt.Sprintf("%ds", *timeoutSec*2), true, "-run", oraclePattern, "./holdout")
	v.RaceStressGatePass = raceOK
	if !raceOK {
		v.RaceErrorSnippet = trimOutput(raceOut, 800)
		v.NormalizedTSanSignatures = extractTSanSignatures(raceOut)
	}

	v.DurationMS = time.Since(start).Milliseconds()

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func runGoTest(dir, timeout string, race bool, extraArgs ...string) (bool, string) {
	args := []string{"test", "-count=1", "-timeout=" + timeout}
	if race {
		args = append(args, "-race")
	}
	args = append(args, extraArgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return err == nil, buf.String()
}

func runASTAudit(rootDir, baseDir, candDir string) ASTReport {
	cmd := exec.Command("go", "run", "./cmd/astaudit", "-base", baseDir, "-candidate", candDir)
	cmd.Dir = rootDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &bytes.Buffer{}
	_ = cmd.Run()
	var rep ASTReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		return ASTReport{Clean: false, FindingCount: 1, Findings: []ASTFinding{{Rule: "AUDIT_PARSE_ERROR", Detail: err.Error()}}}
	}
	return rep
}

func extractTSanSignatures(out string) []string {
	if !strings.Contains(out, "DATA RACE") {
		return nil
	}
	blocks := strings.Split(out, "WARNING: DATA RACE")
	sigSet := make(map[string]struct{})
	for _, b := range blocks[1:] {
		lines := strings.Split(b, "\n")
		var norm []string
		for _, ln := range lines {
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, "==================") {
				break
			}
			ln = hexAddrRe.ReplaceAllString(ln, "0xADDR")
			ln = goroutRe.ReplaceAllString(ln, "goroutine N")
			ln = lineNumRe.ReplaceAllString(ln, ".go:LINE")
			norm = append(norm, ln)
			if len(norm) >= 12 {
				break
			}
		}
		if len(norm) > 0 {
			h := sha256.Sum256([]byte(strings.Join(norm, "\n")))
			sigSet["tsan-"+hex.EncodeToString(h[:8])] = struct{}{}
		}
	}
	outSigs := make([]string, 0, len(sigSet))
	for s := range sigSet {
		outSigs = append(outSigs, s)
	}
	sort.Strings(outSigs)
	return outSigs
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "holdout" {
				if path != src {
					return filepath.SkipDir
				}
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		outPath := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return err
		}
		out, err := os.Create(outPath)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func trimOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "...[truncated]"
}
