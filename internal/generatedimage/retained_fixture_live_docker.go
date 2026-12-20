//go:build live_docker

package generatedimage

import (
	"context"
	"errors"
)

// PrepareRetainedFixtureImage uses the pinned Node recipe and real runtime
// scripts for a prebuilt, dependency-free lifecycle test application. Only
// the live Docker test build exposes this helper. It never invokes Docker.
func PrepareRetainedFixtureImage(ctx context.Context, workspace, operation, component string) (string, string, error) {
	if component != "api" && component != "web" {
		return "", "", errors.New("unexpected retained fixture component")
	}
	root := "apps/" + component
	definition := componentDefinition{
		name: component, rootDirectory: root, installDirectory: root,
		packageManager: "npm", baseImage: nodeImages["20"],
	}
	if component == "web" {
		definition.staticOutputDirectory = "dist"
	}
	layout, err := prepareBuildContext(ctx, workspace, operation, definition, contextLimits{})
	if err != nil {
		return "", "", err
	}
	if err := writeRecipe(layout, definition); err != nil {
		return "", "", err
	}
	return layout.contextDirectory, layout.containerfile, nil
}
