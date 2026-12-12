// Command execution-templates renders and validates offline execution template values.
// It shares the provider's canonical recipe identity and validation.
package main

import (
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/goccy/go-yaml"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 2 && args[0] == "-validate" {
		return validate(args[1])
	}
	if len(args) != 2 && len(args) != 5 && len(args) != 6 {
		return fmt.Errorf("usage: execution-templates RECIPE_FILE " +
			"[ENVIRONMENT_IMAGE DERIVATIVE_IMAGE INCOMPATIBLE_IMAGE [PYTHON_IMAGE]] OUTPUT_FILE; " +
			"or execution-templates -validate TEMPLATES_FILE")
	}
	fixture := len(args) >= 5
	input, err := os.ReadFile(args[0]) // #nosec G703 -- local operator explicitly selects the recipe file.
	if err != nil {
		return err
	}
	var recipes struct {
		Recipes map[string]map[string]any `yaml:"recipes"`
	}
	if err := yaml.UnmarshalWithOptions(input, &recipes, yaml.DisallowUnknownField()); err != nil {
		return err
	}
	if len(recipes.Recipes) == 0 {
		return fmt.Errorf("empty template recipes")
	}
	definitions := make(map[string]any, len(recipes.Recipes))
	for id, recipe := range recipes.Recipes {
		quota, ok := recipe["maxEnvironments"]
		if !ok {
			return fmt.Errorf("recipe %s requires maxEnvironments", id)
		}
		delete(recipe, "maxEnvironments")
		entry, err := revisionEntry(id, recipe)
		if err != nil {
			return err
		}
		if fixture {
			recipe["image"] = fixtureImage(id, args[1], args[2:len(args)-1])
		}
		encoded, err := yaml.Marshal(recipe)
		if err != nil {
			return err
		}
		var spec provider.ProfileSpec
		if err := yaml.UnmarshalWithOptions(encoded, &spec, yaml.DisallowUnknownField()); err != nil {
			return err
		}
		revision, err := provider.CanonicalTemplateRevision(spec)
		if err != nil {
			return err
		}
		definitions[id] = map[string]any{"default": revision, "maxEnvironments": quota, "revisions": map[string]any{revision: entry}}
	}
	output, err := yaml.Marshal(map[string]any{"templates": definitions})
	if err != nil {
		return err
	}
	profiles, err := writeTemplates(output, args[len(args)-1])
	if err != nil {
		return err
	}
	if fixture {
		_, err = fmt.Fprintln(stdout, profiles.DefaultRevision("go"))
	}
	return err
}

// fixtureControls names the recipes the Kind harness gives their own images,
// in argument order after ENVIRONMENT_IMAGE.
var fixtureControls = []string{"operator-utility", "incompatible-derivative", "python"}

func fixtureImage(id, environment string, controls []string) string {
	if i := slices.Index(fixtureControls, id); i >= 0 && i < len(controls) {
		return controls[i]
	}
	return environment
}

// revisionEntry moves revision fields outside the hashed recipe into the entry.
func revisionEntry(id string, recipe map[string]any) (map[string]any, error) {
	if err := checkRetention(id, recipe); err != nil {
		return nil, err
	}
	entry := map[string]any{"execution": recipe}
	for _, field := range []string{"display", "workspaceRetention"} {
		if value := recipe[field]; value != nil {
			entry[field] = value
		}
		delete(recipe, field)
	}
	return entry, nil
}

// LoadTemplates defaults an explicit empty workspaceRetention; the chart schema rejects it.
func checkRetention(id string, fields map[string]any) error {
	if value, ok := fields["workspaceRetention"]; ok && (value == nil || value == "") {
		return fmt.Errorf("template %s: set workspaceRetention to Retain or Delete, or omit it", id)
	}
	return nil
}

func validate(path string) error {
	if _, err := provider.LoadTemplates(path); err != nil {
		return err
	}
	input, err := os.ReadFile(path) // #nosec G703 -- operator-selected values file.
	if err != nil {
		return err
	}
	var values struct {
		Templates map[string]struct {
			Revisions map[string]map[string]any `yaml:"revisions"`
		} `yaml:"templates"`
	}
	if err := yaml.Unmarshal(input, &values); err != nil {
		return err
	}
	for id, template := range values.Templates {
		for _, revision := range template.Revisions {
			if err := checkRetention(id, revision); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeTemplates(output []byte, path string) (*provider.Profiles, error) {
	// Validate before publishing; invalid input must not leave a usable-looking output.
	tmp, err := os.CreateTemp("", "execution-templates-*.yaml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(output); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	profiles, err := provider.LoadTemplates(tmp.Name())
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G703 -- operator-selected output path; existing files are never overwritten.
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(output); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return profiles, nil
}
