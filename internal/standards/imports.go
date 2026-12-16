package standards

import (
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"text/scanner"
)

func modulePath(root string, layers []string) (string, error) {
	if len(layers) == 0 {
		return "", nil
	}
	body, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\""), nil
		}
	}
	return "", nil
}

// Prefer the most specific prefix and respect component boundaries.
func layerOf(file string, layers []string) int {
	best, size := -1, -1
	for i, layer := range layers {
		prefix := strings.TrimSuffix(layer, "/")
		if len(prefix) > size && (file == prefix || strings.HasPrefix(file, prefix+"/")) {
			best, size = i, len(prefix)
		}
	}
	return best
}

func reverseCount(file string, body []byte, module string, layers []string) (int, error) {
	from := layerOf(file, layers)
	if from <= 0 {
		return 0, nil
	}
	var imports []string
	switch strings.ToLower(path.Ext(file)) {
	case ".go":
		f, err := parser.ParseFile(token.NewFileSet(), file, body, parser.ImportsOnly)
		if err != nil {
			return 0, err
		}
		for _, spec := range f.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return 0, err
			}
			imports = append(imports, strings.TrimPrefix(name, module+"/"))
		}
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		imports = jsImports(body)
	}
	n := 0
	for _, name := range imports {
		if strings.HasPrefix(name, "./") || strings.HasPrefix(name, "../") {
			name = path.Join(path.Dir(file), name)
		}
		if to := layerOf(name, layers); to >= 0 && to < from {
			n++
		}
	}
	return n, nil
}

// Tokenize only the literal module forms. Scanner skips comments and keeps
// quoted strings intact, including JS single-quoted multi-character strings.
func jsImports(body []byte) []string {
	var s scanner.Scanner
	s.Init(strings.NewReader(string(body)))
	s.Mode = scanner.ScanIdents | scanner.ScanStrings | scanner.ScanRawStrings | scanner.ScanChars | scanner.ScanComments | scanner.SkipComments
	s.Error = func(*scanner.Scanner, string) {}
	var imports []string
	var prev, before string
	for tok := s.Scan(); tok != scanner.EOF; tok = s.Scan() {
		word := s.TokenText()
		if (tok == scanner.String || tok == scanner.Char) && len(word) >= 2 {
			if prev == "from" || prev == "import" || prev == "(" && (before == "require" || before == "import") {
				imports = append(imports, word[1:len(word)-1])
			}
		}
		before, prev = prev, word
	}
	return imports
}
