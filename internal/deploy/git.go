package deploy

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const pendingLimit = 10

var fullSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

type DeployCommit struct {
	Hash        string    `json:"hash"`
	ShortHash   string    `json:"shortHash"`
	Subject     string    `json:"subject"`
	CommittedAt time.Time `json:"committedAt"`
}

func shortHash(hash string) string {
	return hash[:min(8, len(hash))]
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := probe(ctx, dir, 1<<20, "git", append([]string{"--no-optional-locks"}, args...)...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimRight(out, "\r\n"), nil
}

func gitLog(ctx context.Context, dir string, limit int, revisions ...string) ([]DeployCommit, error) {
	args := []string{"log", "--no-show-signature", "-n", strconv.Itoa(limit), "--format=%H%x00%ct%x00%s"}
	args = append(args, revisions...)
	out, err := git(ctx, dir, append(args, "--")...)
	if err != nil || out == "" {
		return nil, err
	}
	var commits []DeployCommit
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.SplitN(line, "\x00", 3)
		if len(fields) != 3 || !fullSHA.MatchString(fields[0]) {
			return nil, fmt.Errorf("unexpected git log entry")
		}
		seconds, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git commit time: %w", err)
		}
		commits = append(commits, DeployCommit{
			Hash: fields[0], ShortHash: shortHash(fields[0]), Subject: fields[2],
			CommittedAt: time.Unix(seconds, 0).UTC(),
		})
	}
	return commits, nil
}

func readHead(ctx context.Context, dir string) (DeployCommit, error) {
	commits, err := gitLog(ctx, dir, 1, "HEAD")
	if err != nil {
		return DeployCommit{}, err
	}
	if len(commits) == 0 {
		return DeployCommit{}, fmt.Errorf("no HEAD commit")
	}
	return commits[0], nil
}

// Always compare against the sampled HEAD, even if the workspace moves during
// detection. Without an installed SHA the timestamp is only an estimate.
func (s *DeployTargetStatus) loadPending(ctx context.Context) error {
	revisions := []string{s.InstalledCommit + ".." + s.HeadCommit}
	if s.InstalledCommit == "" {
		revisions = []string{fmt.Sprintf("--since=@%d", s.InstalledAt.Unix()+1), s.HeadCommit}
	}
	commits, err := gitLog(ctx, s.WorkspacePath, pendingLimit, revisions...)
	if err != nil {
		return err
	}
	if len(commits) > 0 {
		s.PendingCommits = commits
	}
	s.PendingCount = len(commits)
	if len(commits) < pendingLimit {
		return nil
	}
	count, err := git(ctx, s.WorkspacePath, append([]string{"rev-list", "--count"}, revisions...)...)
	if err != nil {
		return err
	}
	s.PendingCount, err = strconv.Atoi(count)
	return err
}
