package transport

import (
	"bufio"
	"os"
	"regexp"
	"strconv"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

func TestGeneratedWailsBindingsKeepTransportMethodIDs(t *testing.T) {
	file, err := os.Open(reporoot.Path(t, "frontend/bindings/agent-overflow/app.ts"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close the generated bindings: %v", err)
		}
	}()

	functionPattern := regexp.MustCompile(`^export function ([A-Za-z0-9_]+)\(`)
	idPattern := regexp.MustCompile(`\$Call\.ByID\(([0-9]+)`)
	generated := make(map[string]uint32, len(GeneratedMethods))
	currentMethod := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if match := functionPattern.FindStringSubmatch(line); match != nil {
			if currentMethod != "" {
				t.Fatalf("generated binding %s has no $Call.ByID before %s", currentMethod, match[1])
			}
			currentMethod = match[1]
			continue
		}
		if currentMethod == "" {
			continue
		}
		match := idPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		parsed, err := strconv.ParseUint(match[1], 10, 32)
		if err != nil {
			t.Fatalf("parse generated binding id for %s: %v", currentMethod, err)
		}
		generated[currentMethod] = uint32(parsed)
		currentMethod = ""
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if currentMethod != "" {
		t.Fatalf("generated binding %s has no $Call.ByID", currentMethod)
	}
	if len(generated) != len(GeneratedMethods) {
		t.Fatalf("generated Wails methods = %d, transport methods = %d", len(generated), len(GeneratedMethods))
	}
	for _, method := range GeneratedMethods {
		if got, ok := generated[method.Name]; !ok || got != method.ID {
			t.Errorf("generated Wails id for %s = %d (present=%v), want %d", method.Name, got, ok, method.ID)
		}
	}
}
