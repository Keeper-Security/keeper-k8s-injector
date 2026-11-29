package sidecar

import (
	"strings"
	"testing"
)

// TestFormatAsPropertiesEscapesNewlines guards against a multi-line field value injecting a
// spurious extra property line (which would break java.util.Properties parsing).
func TestFormatAsPropertiesEscapesNewlines(t *testing.T) {
	data := map[string]interface{}{
		"password": "ok\nadmin.enabled=true",
	}
	output := string(formatAsProperties(data))
	if strings.Contains(output, "\nadmin.enabled=true") {
		t.Errorf("newline not escaped — value injected a spurious property line: %q", output)
	}
	if !strings.Contains(output, `password=ok\nadmin.enabled=true`) {
		t.Errorf("expected escaped newline in value, got: %q", output)
	}
	if got := strings.Count(strings.TrimSpace(output), "\n"); got != 0 {
		t.Errorf("expected a single line, got %d newlines: %q", got, output)
	}
}

func TestFormatAsProperties(t *testing.T) {
	data := map[string]interface{}{
		"username": "admin",
		"password": "secret123",
		"hostname": "db.example.com",
	}

	result := formatAsProperties(data)
	output := string(result)

	// Check all key-value pairs are present
	if !strings.Contains(output, "username=admin") {
		t.Errorf("missing username in properties output: %s", output)
	}
	if !strings.Contains(output, "password=secret123") {
		t.Errorf("missing password in properties output: %s", output)
	}
	if !strings.Contains(output, "hostname=db.example.com") {
		t.Errorf("missing hostname in properties output: %s", output)
	}

	// Check format is correct (key=value\n)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 3 {
		t.Errorf("expected 3 lines, got %d", len(lines))
	}
	for _, line := range lines {
		if !strings.Contains(line, "=") {
			t.Errorf("line doesn't contain '=': %s", line)
		}
	}
}

func TestFormatAsYAML(t *testing.T) {
	data := map[string]interface{}{
		"username": "admin",
		"password": "secret123",
	}

	result, err := formatAsYAML(data)
	if err != nil {
		t.Fatalf("formatAsYAML() error = %v", err)
	}

	output := string(result)

	// Check YAML format
	if !strings.Contains(output, "username: admin") {
		t.Errorf("missing username in YAML output: %s", output)
	}
	if !strings.Contains(output, "password: secret123") {
		t.Errorf("missing password in YAML output: %s", output)
	}
}

func TestFormatAsINI(t *testing.T) {
	data := map[string]interface{}{
		"username": "admin",
		"password": "secret123",
	}

	result := formatAsINI(data)
	output := string(result)

	// Check INI format with [secret] section
	if !strings.HasPrefix(output, "[secret]\n") {
		t.Errorf("INI output should start with [secret]: %s", output)
	}

	if !strings.Contains(output, "username=admin") {
		t.Errorf("missing username in INI output: %s", output)
	}
	if !strings.Contains(output, "password=secret123") {
		t.Errorf("missing password in INI output: %s", output)
	}
}

func TestFormatAsProperties_EmptyData(t *testing.T) {
	data := map[string]interface{}{}
	result := formatAsProperties(data)

	if len(result) != 0 {
		t.Errorf("expected empty output for empty data, got: %s", string(result))
	}
}

func TestFormatAsYAML_ComplexTypes(t *testing.T) {
	data := map[string]interface{}{
		"string": "value",
		"number": 42,
		"bool":   true,
		"nested": map[string]interface{}{
			"key": "nested-value",
		},
	}

	result, err := formatAsYAML(data)
	if err != nil {
		t.Fatalf("formatAsYAML() error = %v", err)
	}

	output := string(result)

	// Verify complex types are handled
	if !strings.Contains(output, "string: value") {
		t.Errorf("missing string in YAML")
	}
	if !strings.Contains(output, "number: 42") {
		t.Errorf("missing number in YAML")
	}
	if !strings.Contains(output, "bool: true") {
		t.Errorf("missing bool in YAML")
	}
}

// Env output must be byte-for-byte stable, so the file only changes when a value does.
func TestFormatAsEnv_SortedAndStable(t *testing.T) {
	data := map[string]interface{}{}
	for _, k := range []string{"zeta", "alpha", "mu", "beta", "omega", "kappa", "delta", "pi"} {
		data[k] = "v-" + k
	}
	first := string(formatAsEnv(data))
	want := "ALPHA=v-alpha\nBETA=v-beta\nDELTA=v-delta\nKAPPA=v-kappa\nMU=v-mu\nOMEGA=v-omega\nPI=v-pi\nZETA=v-zeta\n"
	if first != want {
		t.Fatalf("got\n%s\nwant\n%s", first, want)
	}
	for i := 0; i < 50; i++ {
		if got := string(formatAsEnv(data)); got != first {
			t.Fatalf("output changed between calls:\n%s\nvs\n%s", got, first)
		}
	}
}
