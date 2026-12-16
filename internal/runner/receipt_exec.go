package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
	"github.com/JacobZyy/jtao/internal/verifyenv"
)

const (
	defaultReceiptTimeout   = 10 * time.Minute
	defaultOffloadThreshold = 2048
)

// OffloadHook persists large outputs externally (e.g. via internal/memory Artifact)
// and returns a short artifact reference such as "artifact:...".
type OffloadHook func(ctx context.Context, workspaceRoot, sessionID, workItemID, tool, content string) (string, error)

// ReceiptRecord is the runner-owned execution proof payload passed to a ReceiptSink.
type ReceiptRecord struct {
	TreeHash      string
	WorkItemID    string
	NodeID        string
	RunID         string
	Command       string
	Args          []string
	EnvSHA256     string `json:"EnvSHA256,omitempty"`
	Cwd           string
	ExitCode      int
	TimedOut      bool
	DurationMs    int64
	StdoutSHA256  string
	StderrSHA256  string
	OutputExcerpt string
	FailureKind   verifyenv.FailureKind `json:"FailureKind,omitempty"`
	ArtifactRef   string
	ExecError     string
}

// ReceiptSink persists a ReceiptRecord and returns its canonical receipt ID ("receipt:...").
type ReceiptSink func(ctx context.Context, workspaceRoot string, rec ReceiptRecord) (string, error)

// ReceiptExecInput describes a verification command to execute and attest.
type ReceiptExecInput struct {
	WorkspaceRoot string
	ExecutionCwd  string
	WorkItemID    string
	NodeID        string
	RunID         string
	SessionID     string
	Command       string
	Args          []string
	Timeout       time.Duration
	Env           []string // Explicit KEY=VALUE overrides from verifyenv.Entries.
	ReadOnly      bool
}

// ReceiptExecOutput returns both the recorded receipt ID and full process telemetry.
type ReceiptExecOutput struct {
	ReceiptID string        `json:"receiptId"`
	Record    ReceiptRecord `json:"record"`
	Result    ProcessResult `json:"-"`
}

// ReceiptExecutor runs real verification commands and emits tamper-evident receipts.
type ReceiptExecutor struct {
	Sink    ReceiptSink
	Offload OffloadHook
}

// RunAndRecord executes the command inside executionCwd, hashes outputs, optionally
// offloads large output, and persists the receipt via Sink.
func (e ReceiptExecutor) RunAndRecord(ctx context.Context, in ReceiptExecInput) (ReceiptExecOutput, error) {
	if strings.TrimSpace(in.Command) == "" {
		return ReceiptExecOutput{}, fmt.Errorf("receipt command is required")
	}
	cwd := strings.TrimSpace(in.ExecutionCwd)
	if cwd == "" {
		cwd = in.WorkspaceRoot
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return ReceiptExecOutput{}, fmt.Errorf("resolve execution cwd: %w", err)
	}
	var beforeTree string
	if inside, probeErr := snapshotGit(absCwd, "", nil, "rev-parse", "--is-inside-work-tree"); probeErr == nil && strings.TrimSpace(string(inside)) == "true" {
		beforeTree, err = ScopedTree(absCwd, "")
		if err != nil {
			return ReceiptExecOutput{}, err
		}
	}
	timeout := in.Timeout
	if timeout <= 0 {
		timeout = defaultReceiptTimeout
	}

	cfg, err := configfile.LoadExecutionConfig()
	if err != nil {
		return ReceiptExecOutput{}, err
	}
	// os/exec and envLookup both honor the last occurrence of a key. Keep the
	// inherited environment out of the receipt and apply overrides before PATH lookup.
	env := buildExecutionEnv(append(os.Environ(), in.Env...), cfg)
	var procRes ProcessResult
	var startErr error

	if info, statErr := os.Stat(absCwd); statErr != nil {
		startErr = &os.PathError{Op: "chdir", Path: absCwd, Err: statErr}
		procRes = ProcessResult{ExitCode: -1, StartFailed: true, Err: startErr}
	} else if !info.IsDir() {
		startErr = &os.PathError{Op: "chdir", Path: absCwd, Err: syscall.ENOTDIR}
		procRes = ProcessResult{ExitCode: -1, StartFailed: true, Err: startErr}
	} else {
		cmdName := in.Command
		if !strings.ContainsRune(cmdName, filepath.Separator) {
			resolved, resErr := ResolveBinaryInEnv(cmdName, env)
			if resErr != nil {
				startErr = resErr
			} else {
				cmdName = resolved
				env = BuildAugmentedEnv(env, filepath.Dir(resolved))
			}
		}
		args := in.Args
		if startErr == nil && in.ReadOnly {
			cmdName, args, startErr = readOnlyVerifyCommand(cmdName, args, env)
		}
		if startErr == nil {
			procRes = ExecProcessGroup(ctx, cmdName, args, absCwd, env, timeout)
			if procRes.StartFailed {
				startErr = procRes.Err
			}
		} else {
			procRes = ProcessResult{ExitCode: -1, StartFailed: true, Err: startErr}
		}
	}

	execError := ""
	stderr := procRes.Stderr
	if procRes.StartFailed && startErr != nil {
		execError = formatStartError(in.Command, absCwd, startErr)
		if strings.TrimSpace(stderr) == "" {
			stderr = execError
			procRes.Stderr = stderr
		}
	} else if beforeTree != "" {
		afterTree, snapshotErr := ScopedTree(absCwd, "")
		if snapshotErr != nil {
			execError = fmt.Sprintf("post-command tree snapshot failed: %v", snapshotErr)
		} else if afterTree != beforeTree {
			execError = fmt.Sprintf("working tree drift during verification: %s -> %s", beforeTree, afterTree)
		}
		if execError != "" {
			beforeTree = ""
		}
	}
	combined := verifyenv.Redact(strings.TrimSpace(procRes.Stdout+"\n"+stderr), env)
	execError = verifyenv.Redact(execError, env)
	var kind verifyenv.FailureKind
	var pos int
	if procRes.ExitCode != 0 || procRes.TimedOut || execError != "" {
		kind, pos = verifyenv.Classify(execError, procRes.TimedOut, combined)
	}

	artifactRef := ""
	if e.Offload != nil && len(combined) >= defaultOffloadThreshold {
		if ref, err := e.Offload(ctx, in.WorkspaceRoot, in.SessionID, in.WorkItemID, "receipt:"+in.Command, combined); err == nil {
			artifactRef = ref
		}
	}

	rec := ReceiptRecord{
		TreeHash:      beforeTree,
		WorkItemID:    in.WorkItemID,
		NodeID:        in.NodeID,
		RunID:         in.RunID,
		Command:       in.Command,
		Args:          append([]string(nil), in.Args...),
		EnvSHA256:     verifyenv.Digest(in.Env),
		Cwd:           absCwd,
		ExitCode:      procRes.ExitCode,
		TimedOut:      procRes.TimedOut,
		DurationMs:    procRes.ElapsedMs,
		StdoutSHA256:  hashText(procRes.Stdout),
		StderrSHA256:  hashText(stderr),
		OutputExcerpt: verifyenv.FailureExcerpt(combined, pos),
		FailureKind:   kind,
		ArtifactRef:   artifactRef,
		ExecError:     execError,
	}

	receiptID := ""
	if e.Sink != nil {
		receiptID, err = e.Sink(ctx, in.WorkspaceRoot, rec)
		if err != nil {
			return ReceiptExecOutput{Record: rec, Result: procRes}, fmt.Errorf("persist receipt: %w", err)
		}
	}

	return ReceiptExecOutput{
		ReceiptID: receiptID,
		Record:    rec,
		Result:    procRes,
	}, nil
}

func readOnlyVerifyCommand(command string, args, env []string) (string, []string, error) {
	if runtime.GOOS == "darwin" {
		const profile = `(version 1) (allow default) (deny file-write*) (deny network*) (allow file-write-data (literal "/dev/null"))`
		return "/usr/bin/sandbox-exec", append([]string{"-p", profile, command}, args...), nil
	}
	codex, err := ResolveBinaryInEnv("codex", env)
	if err != nil {
		return "", nil, fmt.Errorf("read-only verification requires the Codex sandbox: %w", err)
	}
	return codex, append([]string{"sandbox", "--permission-profile", ":read-only", "--", command}, args...), nil
}

func formatStartError(command, cwd string, err error) string {
	if err == nil {
		return ""
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Op == "chdir" {
		return fmt.Sprintf("verify command %q failed to start: working directory %q: %v", command, cwd, pathErr.Err)
	}
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Sprintf("verify command %q not found in PATH", command)
	}
	if errors.Is(err, os.ErrPermission) {
		return fmt.Sprintf("verify command %q permission denied: %v", command, err)
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Sprintf("verify command %q not found: %v", command, err)
	}
	return fmt.Sprintf("verify command %q failed to start: %v", command, err)
}

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
