package workflow

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

type ReviewFinding struct {
	Location string `json:"location"`
	Evidence string `json:"evidence"`
	Severity string `json:"severity"`
	Fix      string `json:"fix"`
}

type ReviewVerdict struct {
	SpecStatus string          `json:"specStatus"`
	TreeHash   string          `json:"treeHash"`
	Standards  []ReviewFinding `json:"standards"`
	Spec       []ReviewFinding `json:"spec"`
	Verdict    string          `json:"verdict"`
}

// Validate also enforces the hard-finding veto independently of the model.
func (v *ReviewVerdict) Validate() error {
	if v == nil || v.TreeHash == "" || v.Standards == nil || (v.Verdict != "pass" && v.Verdict != "changes-requested") {
		return fmt.Errorf("invalid dual-axis review verdict")
	}
	switch v.SpecStatus {
	case "", "available": // Older verdicts always required both axes.
		if v.Spec == nil {
			return fmt.Errorf("missing spec axis")
		}
		v.SpecStatus = "available"
	case "missing":
		if len(v.Spec) != 0 {
			return fmt.Errorf("unexpected findings without spec")
		}
		v.Spec = []ReviewFinding{}
	default:
		return fmt.Errorf("invalid spec status")
	}
	for _, axis := range [][]ReviewFinding{v.Standards, v.Spec} {
		if len(axis) > 3 {
			return fmt.Errorf("too many review findings")
		}
		for i := range axis {
			f := &axis[i]
			f.Location = NormalizeReviewLocation(f.Location)
			if strings.TrimSpace(f.Location) == "" || strings.TrimSpace(f.Evidence) == "" || strings.TrimSpace(f.Fix) == "" || (f.Severity != "hard" && f.Severity != "judgement") {
				return fmt.Errorf("invalid review finding")
			}
			if f.Severity == "hard" {
				v.Verdict = "changes-requested"
			}
		}
	}
	return nil
}

// NormalizeReviewLocation accepts checkout-relative paths from either OS.
func NormalizeReviewLocation(raw string) string {
	loc := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	if loc == "general" {
		return loc
	}
	name, line, ok := strings.Cut(loc, ":")
	name = path.Clean(name)
	if !ok || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\x00\r\n") {
		return ""
	}
	n, err := strconv.ParseUint(line, 10, 63)
	if err != nil || n == 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", name, n)
}

// HasRejectedTree reports whether tree matches any previously rejected review tree hash.
func (h *NodeHandoff) HasRejectedTree(tree string) bool {
	if h == nil || tree == "" {
		return false
	}
	for _, rejected := range h.RejectedTreeHashes {
		if rejected == tree {
			return true
		}
	}
	return h.TreeHash == tree && h.ReviewVerdict != nil && h.ReviewVerdict.Verdict == "changes-requested"
}

const maxApprovedReviewHistory = 64

func cloneValidPassingVerdict(v *ReviewVerdict, tree string) *ReviewVerdict {
	if v == nil || tree == "" || v.TreeHash != tree {
		return nil
	}
	cp := *v
	if v.Standards != nil {
		cp.Standards = make([]ReviewFinding, len(v.Standards))
		copy(cp.Standards, v.Standards)
	}
	if v.Spec != nil {
		cp.Spec = make([]ReviewFinding, len(v.Spec))
		copy(cp.Spec, v.Spec)
	}
	if cp.Validate() != nil || cp.Verdict != "pass" {
		return nil
	}
	return &cp
}

// ApprovedReviewFor returns a copy of a valid prior passing review verdict for tree, if any.
func (h *NodeHandoff) ApprovedReviewFor(tree string) *ReviewVerdict {
	if h == nil || tree == "" {
		return nil
	}
	if h.ApprovedReviews != nil {
		if cp := cloneValidPassingVerdict(h.ApprovedReviews[tree], tree); cp != nil {
			return cp
		}
	}
	if h.ApprovedTreeHash == tree {
		if cp := cloneValidPassingVerdict(h.ApprovedVerdict, tree); cp != nil {
			return cp
		}
	}
	if h.TreeHash == tree {
		if cp := cloneValidPassingVerdict(h.ReviewVerdict, tree); cp != nil {
			return cp
		}
	}
	return nil
}

// preserveReviewHistory retains all previously rejected tree hashes and valid
// passing approvals keyed by treeHash across remediation, refresh, and resume transitions.
func preserveReviewHistory(previous, current *NodeHandoff) {
	if current == nil {
		return
	}
	var rejected []string
	if previous != nil {
		rejected = mergeUniqueStrings(rejected, previous.RejectedTreeHashes)
		if previous.TreeHash != "" && previous.ReviewVerdict != nil && previous.ReviewVerdict.Verdict == "changes-requested" {
			rejected = mergeUniqueStrings(rejected, []string{previous.TreeHash})
		}
	}
	rejected = mergeUniqueStrings(rejected, current.RejectedTreeHashes)
	if current.TreeHash != "" && current.ReviewVerdict != nil && current.ReviewVerdict.Verdict == "changes-requested" {
		rejected = mergeUniqueStrings(rejected, []string{current.TreeHash})
	}
	current.RejectedTreeHashes = rejected

	approved := map[string]*ReviewVerdict{}
	recordApproved := func(tree string, v *ReviewVerdict) {
		if cp := cloneValidPassingVerdict(v, tree); cp != nil {
			approved[tree] = cp
		}
	}
	var latest string
	if previous != nil {
		for tree, v := range previous.ApprovedReviews {
			recordApproved(tree, v)
		}
		recordApproved(previous.ApprovedTreeHash, previous.ApprovedVerdict)
		recordApproved(previous.TreeHash, previous.ReviewVerdict)
		latest = previous.ApprovedTreeHash
		if approved[latest] == nil && approved[previous.TreeHash] != nil {
			latest = previous.TreeHash
		}
	}
	// Only the current verdict can add an approval. History belongs to the store.
	current.ApprovedReviews = nil
	if cp := cloneValidPassingVerdict(current.ReviewVerdict, current.TreeHash); cp != nil {
		latest = current.TreeHash
		approved[latest] = cp
	}

	// Rebuild legacy fields from the same trusted approvals, even on in-place resume.
	current.ApprovedTreeHash, current.ApprovedVerdict = "", nil
	if cp := cloneValidPassingVerdict(approved[latest], latest); cp != nil {
		current.ApprovedTreeHash, current.ApprovedVerdict = latest, cp
	}

	if len(approved) > maxApprovedReviewHistory {
		keys := make([]string, 0, len(approved))
		for k := range approved {
			if k == current.TreeHash || k == current.ApprovedTreeHash {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for len(approved) > maxApprovedReviewHistory && len(keys) > 0 {
			delete(approved, keys[0])
			keys = keys[1:]
		}
	}
	if len(approved) > 0 {
		current.ApprovedReviews = approved
	}
}

// RemediationFilePaths returns hard finding paths, falling back to judgement paths only when no hard findings exist.
func RemediationFilePaths(v *ReviewVerdict) []string {
	if v == nil {
		return nil
	}
	collect := func(hardOnly bool) []string {
		var files []string
		for _, axis := range [][]ReviewFinding{v.Standards, v.Spec} {
			for _, f := range axis {
				if hardOnly && f.Severity != "hard" {
					continue
				}
				file, _, _ := strings.Cut(f.Location, ":")
				files = append(files, strings.TrimSpace(file))
			}
		}
		return files
	}
	if hard := collect(true); len(hard) > 0 {
		return hard
	}
	return collect(false)
}

func normalizeOwnedPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimLeft(s, "/")
	return s
}

func matchesOwnedPrefix(file string, prefixes []string) bool {
	if path.IsAbs(strings.ReplaceAll(strings.TrimSpace(file), "\\", "/")) {
		return false
	}
	normFile := path.Clean(normalizeOwnedPath(file))
	if normFile == "" || normFile == "." || normFile == ".." || strings.HasPrefix(normFile, "../") {
		return false
	}
	for _, raw := range prefixes {
		p := normalizeOwnedPath(raw)
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(normFile, p) {
				return true
			}
		} else if normFile == p || strings.HasPrefix(normFile, p+"/") {
			return true
		}
	}
	return false
}

func filterVerdictForWriter(v *ReviewVerdict, writer TaskNode) *ReviewVerdict {
	if v == nil || len(writer.OwnedPathPrefixes) == 0 {
		return v
	}
	filtered := ReviewVerdict{
		SpecStatus: v.SpecStatus,
		TreeHash:   v.TreeHash,
		Standards:  []ReviewFinding{},
		Spec:       []ReviewFinding{},
		Verdict:    v.Verdict,
	}
	matched := false
	for _, f := range v.Standards {
		file, _, _ := strings.Cut(f.Location, ":")
		if matchesOwnedPrefix(file, writer.OwnedPathPrefixes) {
			filtered.Standards = append(filtered.Standards, f)
			matched = true
		}
	}
	for _, f := range v.Spec {
		file, _, _ := strings.Cut(f.Location, ":")
		if matchesOwnedPrefix(file, writer.OwnedPathPrefixes) {
			filtered.Spec = append(filtered.Spec, f)
			matched = true
		}
	}
	if !matched {
		return nil
	}
	return &filtered
}
