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

package fieldexport

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmfieldfile"
)

// goDCGMConstFieldsEnv names the Bazel runfiles location of go-dcgm's
// generated const_fields.go. Outside Bazel the test asks the go tool.
const goDCGMConstFieldsEnv = "GO_DCGM_CONST_FIELDS_RLOCATION"

// goDCGMConstFieldsPath returns the const_fields.go of the go-dcgm module this
// build uses: from Bazel runfiles, or from the module directory go list reports.
func goDCGMConstFieldsPath(t *testing.T) string {
	t.Helper()

	if location := os.Getenv(goDCGMConstFieldsEnv); location != "" {
		for _, root := range []string{os.Getenv("TEST_SRCDIR"), os.Getenv("RUNFILES_DIR")} {
			if root != "" {
				return filepath.Join(root, location)
			}
		}
		t.Fatalf("%s is set but no Bazel runfiles directory is", goDCGMConstFieldsEnv)
	}

	// go list reports why a lookup failed on stderr, so keep it for the message.
	var stderr strings.Builder
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/NVIDIA/go-dcgm")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("locate the go-dcgm module: %v: %s", err, strings.TrimSpace(stderr.String()))
	}

	return filepath.Join(strings.TrimSpace(string(out)), "pkg", "dcgm", "const_fields.go")
}

// TestGoDCGMFieldInventory reports changes to the current field names and IDs.
// Review the changed fields and update the export rules before refreshing the
// fixture with UPDATE_GO_DCGM_FIELDS=1 go test ./internal/pkg/fieldexport -run '^TestGoDCGMFieldInventory$' -count=1.
func TestGoDCGMFieldInventory(t *testing.T) {
	tables, err := dcgmfieldfile.Read(goDCGMConstFieldsPath(t))
	if err != nil {
		t.Fatal(err)
	}

	rows := fieldInventoryRows(tables.Current)
	path := filepath.Join("testdata", "go_dcgm_fields.csv")
	if os.Getenv("UPDATE_GO_DCGM_FIELDS") == "1" {
		if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	reviewed := strings.Split(strings.TrimSuffix(string(want), "\n"), "\n")
	if slices.Equal(reviewed, rows) {
		return
	}

	var changes []string
	for _, row := range reviewed {
		if !slices.Contains(rows, row) {
			changes = append(changes, "- "+row)
		}
	}
	for _, row := range rows {
		if !slices.Contains(reviewed, row) {
			changes = append(changes, "+ "+row)
		}
	}
	if len(changes) == 0 {
		t.Fatal("go-dcgm field inventory has duplicate or out-of-order rows")
	}

	t.Fatalf("go-dcgm fields changed. Review the changed fields before updating the fixture.\n%s", strings.Join(changes, "\n"))
}

// fieldInventoryRows lists every current name in ID order, then name order
// for IDs shared by multiple names.
func fieldInventoryRows(fields map[string]int) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		if order := cmp.Compare(fields[a], fields[b]); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	})

	rows := make([]string, 1, len(names)+1)
	rows[0] = "id,name"
	for _, name := range names {
		rows = append(rows, fmt.Sprintf("%d,%s", fields[name], name))
	}
	return rows
}
