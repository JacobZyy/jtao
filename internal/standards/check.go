package standards

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	directories = "directoryEntries"
	lines       = "fileLines"
	duplicates  = "duplicateLines"
	reverse     = "reverseDependencies"
	fileNaming  = "fileNaming"
)

var rules = []string{directories, lines, duplicates, reverse, fileNaming}
var defaults = map[string]int{directories: 8, lines: 400, duplicates: 0, reverse: 0, fileNaming: 0}

type Options struct {
	Config                  string
	Freeze, Strict, Changed bool
}

type policy struct {
	Style  *string           `json:"style,omitempty"`
	Budget *int              `json:"budget,omitempty"`
	Exempt map[string]string `json:"exempt,omitempty"`
}
type counts map[string]int
type snapshot map[string]counts
type config struct {
	Rules     map[string]policy `json:"rules,omitempty"`
	Exclude   []string          `json:"exclude,omitempty"`
	Layers    []string          `json:"layers,omitempty"`
	Baselines snapshot          `json:"baselines"`
}

func load(file string, optional bool) (config, error) {
	var c config
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) && optional {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) || !strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
		return c, fmt.Errorf("expected JSON object in %s", file)
	}
	if err := dec.Decode(&c); err != nil {
		return c, err
	}
	for name, p := range c.Rules {
		if p.Style != nil && (name != fileNaming || (*p.Style != "auto" && !slices.Contains(namingStyles, *p.Style))) {
			return c, fmt.Errorf("invalid style %q for %s", *p.Style, name)
		}
		if _, ok := defaults[name]; !ok || p.Budget != nil && *p.Budget < 0 {
			return c, fmt.Errorf("invalid rule or budget: %s", name)
		}
		for path, reason := range p.Exempt {
			if path == "" || strings.TrimSpace(reason) == "" {
				return c, fmt.Errorf("%s exempt %q requires a reason", name, path)
			}
		}
	}
	for name, base := range c.Baselines {
		if _, ok := defaults[name]; !ok {
			return c, fmt.Errorf("unknown baseline rule %s", name)
		}
		for path, n := range base {
			if path == "" || n < 0 {
				return c, fmt.Errorf("invalid baseline for %s %q", name, path)
			}
		}
	}
	for _, pattern := range c.Exclude {
		if _, err := path.Match(pattern, ""); err != nil || !filepath.IsLocal(pattern) || strings.TrimSpace(pattern) == "" {
			return c, fmt.Errorf("invalid exclude %q", pattern)
		}
	}
	seen := map[string]bool{}
	for _, layer := range c.Layers {
		prefix := strings.TrimSuffix(layer, "/")
		if strings.TrimSpace(prefix) == "" || seen[prefix] || !filepath.IsLocal(prefix) || filepath.ToSlash(filepath.Clean(prefix)) != prefix {
			return c, fmt.Errorf("invalid layer %q", layer)
		}
		seen[prefix] = true
	}
	return c, nil
}

func (c config) save(file string) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".standards-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), file)
}

type Finding struct {
	Rule   string `json:"rule"`
	Path   string `json:"path"`
	Actual int    `json:"actual"`
	Budget int    `json:"budget"`
	Limit  int    `json:"limit"`
	Status string `json:"status"`
}
type Report struct {
	Status    string    `json:"status"`
	Skipped   []string  `json:"skipped,omitempty"`
	Recovered []string  `json:"recovered,omitempty"`
	Findings  []Finding `json:"findings"`
}

func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d findings)", r.Status, len(r.Findings))
	for _, s := range r.Skipped {
		fmt.Fprintf(&b, "\nSKIP %s", s)
	}
	const maxLines = 20
	for i, f := range r.Findings {
		if i == maxLines-2-len(r.Skipped) && len(r.Findings)-i > 1 {
			fmt.Fprintf(&b, "\n... %d more (--json for all)", len(r.Findings)-i)
			break
		}
		fmt.Fprintf(&b, "\n%s %s %q actual=%d budget=%d limit=%d", f.Status, f.Rule, f.Path, f.Actual, f.Budget, f.Limit)
	}
	if len(r.Recovered) > 0 {
		fmt.Fprintf(&b, "\nRECOVERED %d", len(r.Recovered))
		for i, file := range r.Recovered {
			if i == maxLines-1 {
				fmt.Fprint(&b, " ... (--json for all)")
				break
			}
			fmt.Fprintf(&b, " %q", file)
		}
	}
	return b.String()
}

func Check(ctx context.Context, workspace string, o Options) (Report, error) {
	if o.Freeze && o.Changed {
		return Report{}, fmt.Errorf("cannot freeze a partial snapshot")
	}
	root, err := repository(ctx, workspace)
	if err != nil {
		return Report{}, err
	}
	if root == "" {
		return Report{Status: "SKIP", Skipped: []string{"outside Git worktree"}}, nil
	}
	file := o.Config
	if file == "" {
		file = filepath.Join(root, ".jtao", "standards.json")
	} else if !filepath.IsAbs(file) {
		file = filepath.Join(workspace, file)
	}
	c, err := load(file, o.Config == "" || o.Freeze)
	if err != nil {
		return Report{}, err
	}
	var output string
	if o.Freeze && o.Config != "" {
		output = file
	}
	data, err := measure(ctx, root, c, o.Changed, output)
	if err != nil {
		return Report{Status: "measure-error"}, fmt.Errorf("measure-error: %w", err)
	}
	r, next := evaluate(c, data, o.Strict)
	if r.Status == "FAIL" && !o.Freeze {
		return r, fmt.Errorf("standards violation")
	}
	if o.Freeze {
		c.Baselines = next
		if err = c.save(file); err != nil {
			return Report{}, err
		}
		r.Status = "FROZEN"
	}
	return r, nil
}

// A missing snapshot means discovery. An empty snapshot enforces all budgets.
func evaluate(c config, data snapshot, strict bool) (Report, snapshot) {
	r := Report{Status: "PASS", Findings: []Finding{}}
	discovery := c.Baselines == nil && !strict
	if discovery {
		r.Status = "STOCK"
	}
	next := snapshot{}
	for _, name := range rules {
		if name == reverse && len(c.Layers) == 0 {
			r.Skipped = append(r.Skipped, name+" (layers undeclared)")
			continue
		}
		p, configured := c.Rules[name]
		if name == fileNaming && !configured {
			continue
		}
		if name == fileNaming {
			// Preserve an empty first freeze so later freezes cannot admit new paths.
			next[name] = counts{}
		}
		budget := defaults[name]
		if p.Budget != nil {
			budget = *p.Budget
		}
		for file := range c.Baselines[name] {
			n, measured := data[name][file]
			if name == duplicates {
				// The duplicate index omits zero counts.
				_, measured = data[lines][file]
			}
			if measured && n <= budget && p.Exempt[file] == "" {
				r.Recovered = append(r.Recovered, file)
			}
		}
		for _, path := range sortedKeys(data[name]) {
			n := data[name][path]
			prior, exists := c.Baselines[name][path]
			if n <= budget || p.Exempt[path] != "" {
				continue
			}
			limit := max(budget, prior)
			status := "BASELINE"
			if discovery {
				status = "STOCK"
			} else if n > limit {
				status = "VIOLATION"
				r.Status = "FAIL"
			}
			r.Findings = append(r.Findings, Finding{name, path, n, budget, limit, status})
			if name == fileNaming && c.Baselines[name] != nil && !exists {
				continue
			}
			if next[name] == nil {
				next[name] = counts{}
			}
			if exists {
				n = min(prior, n)
			}
			next[name][path] = n
		}
	}
	slices.Sort(r.Recovered)
	r.Recovered = slices.Compact(r.Recovered)
	// Keep regressions visible even when the text report is truncated.
	if r.Status == "FAIL" {
		slices.SortStableFunc(r.Findings, func(a, b Finding) int {
			return strings.Compare(b.Status, a.Status)
		})
	}
	return r, next
}
