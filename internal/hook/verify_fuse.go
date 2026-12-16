package hook

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

const shellWordSeparators = " \t\r\n;&|<>()"

var shellAssignment = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*=`)

// Inspect simple commands independently so a file argument in one command
// cannot scope a different command in the same tool call.
func containsFullTestCommand(command string) bool {
	var args []string
	redirectTarget := false
	for command = strings.TrimLeft(command, " \t\r"); command != ""; command = strings.TrimLeft(command, " \t\r") {
		switch {
		case strings.HasPrefix(command, "\\\n"):
			command = command[2:]
		case command[0] == '#':
			_, command, _ = strings.Cut(command, "\n")
			command = "\n" + command
		case strings.HasPrefix(command, "<<"):
			// A heredoc body is data. Leave this shell construct to the host.
			return false
		case strings.ContainsRune("<>", rune(command[0])) || strings.HasPrefix(command, "&>"):
			command = command[1:]
			if command != "" && strings.ContainsRune(">&|", rune(command[0])) {
				command = command[1:]
			}
			redirectTarget = true
		case strings.ContainsRune("\n;&|", rune(command[0])):
			if isFullTestInvocation(args) {
				return true
			}
			args = args[:0]
			redirectTarget = false
			command = command[1:]
		default:
			word, rest, ok := readShellWord(command)
			if !ok {
				return false
			}
			switch {
			case redirectTarget:
				redirectTarget = false
			case rest != "" && strings.ContainsRune("<>", rune(rest[0])) && strings.Trim(command[:len(command)-len(rest)], "0123456789") == "":
				// The numeric prefix in 2>file is a file descriptor.
			default:
				args = append(args, word)
			}
			command = rest
		}
	}
	return isFullTestInvocation(args)
}

func readShellWord(command string) (word, rest string, ok bool) {
	var decoded strings.Builder
	var quote byte
	for i := 0; i < len(command); i++ {
		ch := command[i]
		switch {
		case quote == 0 && strings.ContainsRune(shellWordSeparators, rune(ch)):
			return decoded.String(), command[i:], i > 0
		case ch == quote:
			quote = 0
		case quote == 0 && (ch == '\'' || ch == '"'):
			quote = ch
		case ch == '\\' && quote != '\'':
			if i+1 == len(command) {
				return "", "", false
			}
			next := command[i+1]
			if quote == '"' && !strings.ContainsRune("\\\"$`\n", rune(next)) {
				decoded.WriteByte(ch)
				continue
			}
			i++
			if next != '\n' {
				decoded.WriteByte(next)
			}
		case quote != '\'' && (ch == '`' || strings.HasPrefix(command[i:], "$(")):
			// A substitution can contain its own shell syntax and produce arguments.
			return "", "", false
		default:
			decoded.WriteByte(ch)
		}
	}
	return decoded.String(), "", quote == 0
}

func isFullTestInvocation(args []string) bool {
	for len(args) > 0 && (shellAssignment.MatchString(args[0]) || slices.Contains([]string{"!", "env", "command"}, args[0])) {
		args = args[1:]
	}
	if len(args) == 0 {
		return false
	}
	program, args := path.Base(args[0]), args[1:]
	switch program {
	case "go", "cargo", "node", "pytest":
		if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
			return false
		}
		switch program {
		case "go", "cargo":
			if len(args) == 0 || args[0] != "test" {
				return false
			}
		case "node":
			if !slices.Contains(args, "--test") {
				return false
			}
		}
		for _, arg := range args {
			flag, _, _ := strings.Cut(arg, "=")
			if flag == "-run" || flag == "-k" || flag == "--test-name-pattern" || strings.HasSuffix(arg, ".py") || strings.HasSuffix(arg, "_test.go") {
				return false
			}
		}
		return !hasTargetedTestArgs(args)
	case "pnpm", "npm", "yarn", "vp":
		if len(args) > 0 && (args[0] == "-s" || args[0] == "--silent") {
			args = args[1:]
		}
		runScript := len(args) > 0 && args[0] == "run"
		if runScript {
			args = args[1:]
		}
		if len(args) == 0 {
			return false
		}
		if program == "vp" && runScript {
			return !hasTargetedTestArgs(args)
		}
		if args[0] == "test" || (program == "pnpm" && args[0] == "test:coverage") {
			return !hasTargetedTestArgs(args[1:])
		}
		if runScript || (program == "npm" && args[0] != "exec") {
			return false
		}
		if args[0] == "exec" || args[0] == "dlx" {
			args = args[1:]
		}
	case "npx":
		for len(args) > 0 && slices.Contains([]string{"-y", "--yes", "--no-install"}, args[0]) {
			args = args[1:]
		}
	default:
		return isFullTestRunner(program, args)
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	return len(args) > 0 && isFullTestRunner(path.Base(args[0]), args[1:])
}

func isFullTestRunner(program string, args []string) bool {
	if (program != "vitest" && program != "jest") || slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		return false
	}
	if program == "vitest" && ((len(args) > 0 && args[0] == "run") || slices.Contains(args, "--run")) {
		return !hasTargetedTestArgs(args)
	}
	for i, arg := range args {
		switch arg {
		case "--coverage":
			if i+1 == len(args) || args[i+1] != "false" {
				return !hasTargetedTestArgs(args)
			}
		case "--coverage=true", "--coverage.enabled", "--coverage.enabled=true":
			return !hasTargetedTestArgs(args)
		}
	}
	return false
}

func hasTargetedTestArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, assigned := strings.Cut(arg, "=")
		switch flag {
		case "-t", "--testNamePattern":
			if !assigned && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				value = args[i]
			}
			if strings.TrimSpace(value) != "" {
				return true
			}
		case "-c", "--config", "-r", "--root", "--rootDir", "--dir", "--exclude", "--testPathIgnorePatterns",
			"--outputFile", "--coverageDirectory", "--reporter", "--reporters", "--roots", "--projects":
			// Config, output, and exclusion paths do not select test files.
			if !assigned {
				i++
			}
		default:
			if arg == "" || strings.HasPrefix(arg, "-") || strings.ContainsAny(arg, "*?") {
				continue
			}
			testPath := path.Clean(arg)
			file := path.Base(testPath)
			if strings.Contains(file, ".test.") || strings.Contains(file, ".spec.") || strings.Contains(arg, "$") {
				return true
			}
			for part := range strings.SplitSeq(path.Dir(testPath), "/") {
				if part == "tests" || part == "test" || part == "__tests__" {
					return true
				}
			}
		}
	}
	return false
}
