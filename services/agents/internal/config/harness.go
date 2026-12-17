package config

import (
	"path"
	"regexp"
	"strings"
)

// harnessRe matches a valid profile harness name: a short lowercase word.
var harnessRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// knownHarnesses are the agent CLIs whose binary name EffectiveHarness
// recognizes in a profile command.
var knownHarnesses = map[string]bool{
	"claude": true,
	"agy":    true,
	"codex":  true,
	"gemini": true,
}

// EffectiveHarness returns the agent CLI the profile runs: its harness
// field when set, else the harness inferred from the command template's
// binary (see InferHarness). It is empty for a shell profile without an
// explicit harness, and when the command does not start with a known CLI.
func (p Profile) EffectiveHarness() string {
	if p.Harness != "" {
		return p.Harness
	}
	if p.Type == "shell" {
		return ""
	}
	return InferHarness(p.Command)
}

// InferHarness returns the known agent CLI that a command template starts
// with, or "" when it starts with anything else. Leading `env` and NAME=value
// assignments (and env's options) and `exec` are skipped, and a path is reduced to its last element, so
// "env FOO=1 /opt/bin/claude --model opus" is "claude". A wrapper such as
// bwrap or a script is not looked through: such profiles set harness:.
// A template action ends the binary's name ("agy{{if .PluginDir}} ..." is
// "agy"); a command whose first word is a template action is unknown.
func InferHarness(command string) string {
	fields := strings.Fields(command)
	afterEnv := false
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		// A template action glued to the binary ("agy{{if .PluginDir}}")
		// ends its name; one that starts the word hides it.
		if i := strings.Index(f, "{{"); i >= 0 {
			f = f[:i]
			if f == "" {
				return ""
			}
		}
		if f == "env" || f == "exec" {
			afterEnv = afterEnv || f == "env"
			continue
		}
		if strings.Contains(f, "=") && envVarNameRe.MatchString(f[:strings.Index(f, "=")]) {
			continue
		}
		if afterEnv && strings.HasPrefix(f, "-") {
			if f == "-u" || f == "--unset" {
				i++ // its NAME argument
			}
			continue
		}
		bin := path.Base(strings.Trim(f, `'"`))
		if knownHarnesses[bin] {
			return bin
		}
		return ""
	}
	return ""
}
