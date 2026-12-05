package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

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
