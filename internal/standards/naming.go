package standards

import (
	"path"
	"regexp"
	"strings"
)

// Order determines the winner when frequencies tie.
var namingStyles = []string{"camelCase", "kebab-case", "PascalCase"}

var (
	neutralName = regexp.MustCompile("^[a-z][a-z0-9]*$")
	camelName   = regexp.MustCompile("^[a-z][a-zA-Z0-9]*$")
	kebabName   = regexp.MustCompile("^[a-z][a-z0-9]*(-[a-z0-9]+)+$")
	pascalName  = regexp.MustCompile("^[A-Z][a-zA-Z0-9]*$")
)

func namingStyle(file string, auto bool) string {
	base := path.Base(file)
	if strings.HasPrefix(base, ".") || strings.Contains(base, ".config.") {
		return ""
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if strings.HasSuffix(base, "_test.go") {
		if auto {
			return ""
		}
		stem = strings.TrimSuffix(stem, "_test")
	}
	if prefix, suffix, ok := strings.Cut(stem, "."); ok {
		switch suffix {
		case "test", "spec", "browser.test", "browser.spec", "d":
			if auto {
				return ""
			}
			stem = prefix
		}
	}
	switch stem {
	case "index", "main", "README", "LICENSE", "Makefile", "Dockerfile", "SKILL", "AGENTS", "CLAUDE":
		return ""
	}
	switch {
	case neutralName.MatchString(stem):
		return ""
	case camelName.MatchString(stem):
		return "camelCase"
	case kebabName.MatchString(stem):
		return "kebab-case"
	case pascalName.MatchString(stem):
		return "PascalCase"
	default:
		return "invalid"
	}
}

func namingCounts(files []string, targets map[string]bool, p policy) counts {
	auto := p.Style == nil || *p.Style == "auto"
	votes := counts{}
	styles := make(map[string]string)
	for _, file := range files {
		if p.Exempt[file] != "" {
			continue
		}
		style := namingStyle(file, auto)
		if style == "" {
			continue
		}
		votes[style]++
		if targets[file] {
			styles[file] = style
		}
	}
	want := namingStyles[0]
	if auto {
		for _, style := range namingStyles[1:] {
			if votes[style] > votes[want] {
				want = style
			}
		}
	} else {
		want = *p.Style
	}
	result := counts{}
	for file, style := range styles {
		result[file] = 0
		if style != want {
			result[file] = 1
		}
	}
	return result
}
