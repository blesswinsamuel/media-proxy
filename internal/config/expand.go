package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// expandYAMLNode recursively resolves ${file:...}, ${VAR:-default}, and ${VAR}
// placeholders on all string scalar nodes inside a parsed YAML tree.
// Expanding after YAML parsing prevents secret values containing ':', '#', or
// quotes from breaking YAML structure.
func expandYAMLNode(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		expanded, err := expandPlaceholders(node.Value)
		if err != nil {
			return fmt.Errorf("line %d: %w", node.Line, err)
		}
		node.Value = expanded
		return nil
	}
	for _, child := range node.Content {
		if err := expandYAMLNode(child); err != nil {
			return err
		}
	}
	return nil
}

func expandPlaceholders(input string) (string, error) {
	if !strings.Contains(input, "${") {
		return input, nil
	}
	var out strings.Builder
	out.Grow(len(input))

	i := 0
	for i < len(input) {
		if input[i] == '$' && i+1 < len(input) && input[i+1] == '$' && i+2 < len(input) && input[i+2] == '{' {
			// Escaped $${...} -> literal ${...}
			out.WriteString("${")
			i += 3
			continue
		}
		if input[i] == '$' && i+1 < len(input) && input[i+1] == '{' {
			end := strings.IndexByte(input[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("unclosed placeholder in %q", input)
			}
			expr := input[i+2 : i+2+end]
			val, err := resolvePlaceholder(expr)
			if err != nil {
				return "", err
			}
			out.WriteString(val)
			i = i + 2 + end + 1
			continue
		}
		out.WriteByte(input[i])
		i++
	}
	return out.String(), nil
}

func resolvePlaceholder(expr string) (string, error) {
	if expr == "" {
		return "", fmt.Errorf("empty placeholder ${}")
	}
	if path, ok := strings.CutPrefix(expr, "file:"); ok {
		if path == "" {
			return "", fmt.Errorf("empty file path in ${file:}")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("failed to read secret file %q: %w", path, err)
		}
		val := strings.TrimSpace(string(data))
		if val == "" {
			return "", fmt.Errorf("secret file %q is empty", path)
		}
		return val, nil
	}
	if varName, defVal, hasDefault := strings.Cut(expr, ":-"); hasDefault {
		if varName == "" {
			return "", fmt.Errorf("empty env var name in ${%s}", expr)
		}
		if v, ok := os.LookupEnv(varName); ok && v != "" {
			return v, nil
		}
		return defVal, nil
	}
	v, ok := os.LookupEnv(expr)
	if !ok || v == "" {
		return "", fmt.Errorf("required environment variable %q is unset or empty", expr)
	}
	return v, nil
}
