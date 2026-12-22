package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stacklok/toolhive/pkg/container/runtime"
)

func TestToolHiveDockerRuntimeLinked(t *testing.T) {
	for _, info := range runtime.RegisteredRuntimesByPriority() {
		if info.Name == "docker" {
			return
		}
	}
	t.Fatal("ToolHive Docker runtime is not registered")
}

func TestToolHiveOnePasswordLinked(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	const clients = "github.com/stacklok/toolhive/pkg/secrets/clients"
	if !slices.Contains(strings.Fields(string(out)), clients) {
		t.Fatal("ToolHive 1Password client is not linked")
	}
}
