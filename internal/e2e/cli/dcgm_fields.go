/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmfieldfile"
)

// dcgmFieldsSource finds the go-dcgm field definitions: the copy packaged under
// etc/ in the package root or in the bundle that holds the tools directory, then
// the module cache of a source tree.
func dcgmFieldsSource(ctx context.Context, root, toolsDir string, runner e2eexec.Runner) (string, error) {
	candidates := []string{filepath.Join(root, "etc", "go-dcgm-const-fields.go")}
	if toolsDir != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(filepath.Clean(toolsDir)), "etc", "go-dcgm-const-fields.go"))
	}
	for _, packaged := range candidates {
		if info, err := os.Stat(packaged); err == nil && info.Mode().IsRegular() {
			return packaged, nil
		}
	}
	result := runner.Run(ctx, e2eexec.Command{
		Name: "go",
		Args: []string{"list", "-m", "-f", "{{.Dir}}", "github.com/NVIDIA/go-dcgm"},
		Dir:  root,
	})
	if result.ExitCode != 0 {
		return "", fmt.Errorf("locate go-dcgm field definitions: %s%s", result.Stdout, result.Stderr)
	}

	path := filepath.Join(strings.TrimSpace(string(result.Stdout)), "pkg", "dcgm", "const_fields.go")
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read go-dcgm field definitions: %w", err)
	}

	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("go-dcgm field definitions must be a regular file: %s", path)
	}

	return path, nil
}

// dcgmFieldIDs resolves names as dcgm.GetFieldID does, with current names taking
// precedence over legacy names. Reading the source keeps the E2E CLI cgo-free.
func dcgmFieldIDs(path string) (map[string]int, error) {
	tables, err := dcgmfieldfile.Read(path)
	if err != nil {
		return nil, err
	}

	ids := make(map[string]int, len(tables.Current)+len(tables.Legacy))
	for name, id := range tables.Legacy {
		ids[name] = id
	}
	for name, id := range tables.Current {
		ids[name] = id
	}
	return ids, nil
}
