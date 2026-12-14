package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type installation struct {
	commit      string
	installedAt time.Time
	mtime       time.Time
}

func detect(ctx context.Context, t DeployTargetConfig) (installation, error) {
	var v installation
	if t.Detect.Path != "" {
		info, err := os.Stat(t.Detect.Path)
		if err != nil {
			return v, err
		}
		v.mtime = info.ModTime().UTC()
		v.installedAt = v.mtime
	}
	switch t.Detect.Strategy {
	case StrategySymlink:
		path, err := filepath.EvalSymlinks(t.Detect.Path)
		if err != nil {
			return v, err
		}
		for _, segment := range strings.Split(path, string(filepath.Separator)) {
			if fullSHA.MatchString(segment) {
				v.commit = strings.ToLower(segment)
			}
		}
		if v.commit == "" {
			return v, fmt.Errorf("no commit directory in resolved path")
		}
	case StrategyBinary:
		record, err := readRecord(t.ID)
		if err != nil {
			return v, err
		}
		if record.InstalledCommit == "" {
			// Pre-existing binary: the only evidence is its mtime.
			return v, nil
		}
		if record.ArtifactMtime == nil || !v.mtime.Equal(*record.ArtifactMtime) {
			return v, fmt.Errorf("artifact changed since the recorded install")
		}
		v.commit = record.InstalledCommit
		if !record.InstalledAt.IsZero() {
			v.installedAt = record.InstalledAt
		}
	case StrategyCommand:
		commit, err := commandCommit(ctx, t)
		if err != nil {
			return v, err
		}
		v.commit = commit
		if v.mtime.IsZero() {
			if record, err := readRecord(t.ID); err == nil && record.InstalledCommit == commit {
				v.installedAt = record.InstalledAt
			}
		}
	}
	return v, nil
}

var (
	commandSHA = regexp.MustCompile(`\b[0-9a-fA-F]{40}\b`)
	shortSHA   = regexp.MustCompile(`^[0-9a-fA-F]{7,39}$`)
)

// A detector prints a full SHA or an unambiguous local abbreviation. Never
// treat arbitrary command output as a revision expression or a shell argument.
func commandCommit(ctx context.Context, t DeployTargetConfig) (string, error) {
	if sec := t.Actions.TimeoutSec; sec > 0 && sec < int(probeTimeout/time.Second) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(sec)*time.Second)
		defer cancel()
	}
	out, err := probe(ctx, t.WorkspacePath, 8<<10, "sh", "-c", t.Detect.Command)
	if err != nil {
		return "", fmt.Errorf("detection command: %w", err)
	}
	if sha := commandSHA.FindString(out); sha != "" {
		return strings.ToLower(sha), nil
	}
	if sha := strings.TrimSpace(out); shortSHA.MatchString(sha) {
		return git(ctx, t.WorkspacePath, "rev-parse", "--verify", sha+"^{commit}")
	}
	return "", fmt.Errorf("detection command returned no commit")
}

func processList(ctx context.Context) (string, error) {
	return probe(ctx, "", 8<<20, "ps", "-ww", "-axo", "pid=,lstart=,command=")
}

var processSHA = regexp.MustCompile(`/([0-9a-fA-F]{40})(/|\s|$)`)

// ps lstart has second precision. Compare at that precision so a process
// started in the same second as installation is not spuriously marked stale.
func runningStatus(processes, match string, installed installation) (bool, string) {
	detail := "no matching process"
	for line := range strings.SplitSeq(processes, "\n") {
		if !strings.Contains(line, match) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		command := strings.Join(fields[6:], " ")
		if !strings.Contains(command, match) {
			continue
		}
		start, err := time.Parse(time.ANSIC, strings.Join(fields[1:6], " "))
		if err != nil {
			continue
		}
		detail = fmt.Sprintf("PID %s started %s", fields[0], start.Format(time.RFC3339))
		if m := processSHA.FindStringSubmatch(command); installed.commit != "" && m != nil && !strings.EqualFold(m[1], installed.commit) {
			return true, fmt.Sprintf("%s from %s, installed %s", detail, shortHash(m[1]), shortHash(installed.commit))
		}
		if installed.mtime.Unix() > start.Unix() {
			return true, detail + " before the installed artifact was updated"
		}
	}
	return false, detail
}
