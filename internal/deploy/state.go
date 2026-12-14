package deploy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
)

// Records are keyed by target ID in deploy-state.json, separate from the
// user-editable commands. The mtime retains the filesystem's full precision.
type installRecord struct {
	InstalledCommit string    `json:"installedCommit"`
	InstalledAt     time.Time `json:"installedAt"`
	// Write null for pathless installs to clear a previous artifact timestamp.
	ArtifactMtime *time.Time `json:"artifactMtime"`
}

func statePath() (string, error) {
	dir, err := configfile.ResolveStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "deploy-state.json"), nil
}

func readRecord(id string) (installRecord, error) {
	path, err := statePath()
	if err != nil {
		return installRecord{}, err
	}
	records, err := configfile.Read(path)
	if err != nil {
		return installRecord{}, err
	}
	var record installRecord
	if raw, ok := records[id]; ok {
		if err := json.Unmarshal(raw, &record); err != nil {
			return installRecord{}, fmt.Errorf("parse deploy record %q: %w", id, err)
		}
		if !fullSHA.MatchString(record.InstalledCommit) {
			return installRecord{}, fmt.Errorf("invalid installed commit for %q", id)
		}
	}
	return record, nil
}

func recordInstall(target DeployTargetConfig, commit string) error {
	record := installRecord{InstalledCommit: commit, InstalledAt: time.Now().UTC()}
	if target.Detect.Path != "" {
		info, err := os.Stat(target.Detect.Path)
		if err != nil {
			return fmt.Errorf("stat installed artifact: %w", err)
		}
		record.ArtifactMtime = new(info.ModTime().UTC())
	}

	path, err := statePath()
	if err != nil {
		return err
	}
	lock, err := configfile.Lock(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	records, err := configfile.Read(path)
	if err != nil {
		return err
	}
	records[target.ID], err = configfile.MergeFields(records[target.ID], record)
	if err != nil {
		return err
	}
	return configfile.WriteAtomic(path, records)
}
