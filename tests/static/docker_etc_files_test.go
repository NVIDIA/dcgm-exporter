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

package static_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// shippedEtcFiles lists the files under etc/ that the image and the packages install
// into /etc/dcgm-exporter/. Other files in etc/, such as its README, stay in the source tree.
var shippedEtcFiles = []string{
	"1.x-compatibility-metrics.csv",
	"config.yaml",
	"dcp-metrics-included.csv",
	"default-counters.csv",
}

// imageEtcDir is the image folder that holds the shipped configuration and metric files.
const imageEtcDir = "/etc/dcgm-exporter"

// TestDockerfileInstallsOnlyShippedEtcFiles checks that the Dockerfile copies files from
// etc/ by name, never by a glob or a whole directory, and that the runtime image installs
// exactly the shipped files into /etc/dcgm-exporter/. A new file added to etc/ therefore
// stays out of the image until it is named here and in the Dockerfile.
func TestDockerfileInstallsOnlyShippedEtcFiles(t *testing.T) {
	for _, name := range shippedEtcFiles {
		if _, err := os.Stat(repoPath(t, "etc", name)); err != nil {
			t.Errorf("shipped file etc/%s is missing: %v", name, err)
		}
	}

	stages := dockerfileStages(t)

	const stage = "runtime-distroless"
	if _, ok := stages[stage]; !ok {
		t.Fatalf("Dockerfile has no %s stage", stage)
	}

	var installed []string
	for name, text := range stages {
		copies, err := parseDockerfileCopies(text)
		if err != nil {
			t.Errorf("stage %s: %v", name, err)
			continue
		}

		for _, c := range copies {
			intoEtcDir := c.dest == imageEtcDir || strings.HasPrefix(c.dest, imageEtcDir+"/")

			// Files from another stage must not land in /etc/dcgm-exporter/.
			if c.fromStage != "" {
				if intoEtcDir {
					t.Errorf("stage %s copies %v from stage %s into %s/", name, c.sources, c.fromStage, imageEtcDir)
				}
				continue
			}

			for _, src := range c.sources {
				file, shipped := checkEtcSource(t, name, src)
				if intoEtcDir && !shipped {
					t.Errorf("stage %s copies %q into %s/, which is not a shipped etc file", name, src, imageEtcDir)
				}

				if !shipped {
					continue
				}

				if c.dest != imageEtcDir {
					t.Errorf("stage %s copies %q to %q, want %s/", name, src, c.dest, imageEtcDir)
				}

				if name == stage {
					installed = append(installed, file)
				}
			}
		}
	}

	slices.Sort(installed)
	if !slices.Equal(installed, shippedEtcFiles) {
		t.Errorf("%s installs etc files %v into %s/, want %v", stage, installed, imageEtcDir, shippedEtcFiles)
	}
}

// checkEtcSource reports an error when a build-context source copies etc/ as a directory, by
// pattern, or names a file that is not shipped. It returns the file name under etc/ and
// whether the source is one of the shipped files.
func checkEtcSource(t *testing.T, stage, src string) (string, bool) {
	t.Helper()

	clean := strings.TrimPrefix(path.Clean("/"+src), "/")
	if clean == "" || clean == "etc" {
		t.Errorf("stage %s copies the directory %q, which would include every file in etc/", stage, src)
		return "", false
	}

	file, underEtc := strings.CutPrefix(clean, "etc/")
	if !underEtc {
		return "", false
	}

	if strings.ContainsAny(file, "*?[") {
		t.Errorf("stage %s copies %q by pattern; name each shipped file instead", stage, src)
		return "", false
	}

	if !slices.Contains(shippedEtcFiles, file) {
		t.Errorf("stage %s copies %q, which is not a shipped etc file", stage, src)
		return "", false
	}

	return file, true
}

// TestParseDockerfileCopies covers the COPY and ADD forms the etc file check relies on.
func TestParseDockerfileCopies(t *testing.T) {
	tests := []struct {
		name    string
		stage   string
		want    []dockerfileCopy
		wantErr bool
	}{
		{
			name:  "shell form with flags",
			stage: "COPY --chown=root:root --chmod=644 etc/a etc/b /etc/dcgm-exporter/\n",
			want:  []dockerfileCopy{{sources: []string{"etc/a", "etc/b"}, dest: "/etc/dcgm-exporter"}},
		},
		{
			name:  "json form",
			stage: `ADD ["etc/README.md", "/etc/dcgm-exporter/"]` + "\n",
			want:  []dockerfileCopy{{sources: []string{"etc/README.md"}, dest: "/etc/dcgm-exporter"}},
		},
		{
			name:  "json form with flags",
			stage: `COPY --chmod=644 ["etc/a", "/etc/dcgm-exporter/"]` + "\n",
			want:  []dockerfileCopy{{sources: []string{"etc/a"}, dest: "/etc/dcgm-exporter"}},
		},
		{
			name:  "continuation lines",
			stage: "COPY etc/a \\\n\tetc/b \\\n\t/etc/dcgm-exporter/\n",
			want:  []dockerfileCopy{{sources: []string{"etc/a", "etc/b"}, dest: "/etc/dcgm-exporter"}},
		},
		{
			name:  "lowercase keyword and tab separators",
			stage: "copy\t--chmod=644\tetc/README.md\t/etc/dcgm-exporter/\n",
			want:  []dockerfileCopy{{sources: []string{"etc/README.md"}, dest: "/etc/dcgm-exporter"}},
		},
		{
			name:  "copy from another stage",
			stage: "COPY --from=helper --chown=root:root /opt/root/ /\n",
			want:  []dockerfileCopy{{fromStage: "helper", sources: []string{"/opt/root/"}, dest: "/"}},
		},
		{
			name:  "other instructions are ignored",
			stage: "FROM scratch AS s\nRUN cp etc/a /tmp\n# COPY etc/* /x/\n",
		},
		{
			name:    "json form that does not parse",
			stage:   `COPY ["etc/a", /etc/dcgm-exporter/]` + "\n",
			wantErr: true,
		},
		{
			name:    "missing destination",
			stage:   "COPY etc/a\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDockerfileCopies(tt.stage)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseDockerfileCopies() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !slices.EqualFunc(got, tt.want, func(a, b dockerfileCopy) bool {
				return a.fromStage == b.fromStage && a.dest == b.dest && slices.Equal(a.sources, b.sources)
			}) {
				t.Errorf("parseDockerfileCopies() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// dockerfileStages reads docker/Dockerfile and returns the text of each build stage keyed
// by its stage name. Each stage text starts at its FROM line.
func dockerfileStages(t *testing.T) map[string]string {
	t.Helper()

	data, err := os.ReadFile(repoPath(t, "docker", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}

	stages := map[string]string{}

	var name string
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 1 && strings.EqualFold(fields[0], "FROM") {
			name = fields[len(fields)-1]
		}
		stages[name] += line
	}

	return stages
}

// dockerfileCopy is one COPY or ADD instruction. fromStage is empty when the sources come
// from the build context, and dest is the cleaned destination path.
type dockerfileCopy struct {
	fromStage string
	sources   []string
	dest      string
}

// parseDockerfileCopies returns the COPY and ADD instructions in a stage, in shell or JSON
// form, after joining backslash continuation lines. It returns an error for an instruction
// it cannot read, so an unusual form fails the check instead of being skipped.
func parseDockerfileCopies(stage string) ([]dockerfileCopy, error) {
	var copies []dockerfileCopy
	for _, line := range dockerfileLogicalLines(stage) {
		keyword, rest := cutFirstWord(line)
		if !strings.EqualFold(keyword, "COPY") && !strings.EqualFold(keyword, "ADD") {
			continue
		}

		var c dockerfileCopy

		// Flags come first; the JSON form starts at the first "[".
		for strings.HasPrefix(rest, "--") {
			var flag string
			flag, rest = cutFirstWord(rest)
			if value, ok := strings.CutPrefix(flag, "--from="); ok {
				c.fromStage = value
			}
		}

		var args []string
		if strings.HasPrefix(rest, "[") {
			if err := json.Unmarshal([]byte(rest), &args); err != nil {
				return nil, fmt.Errorf("read JSON form of %q: %w", line, err)
			}
		} else {
			args = strings.Fields(rest)
		}

		if len(args) < 2 {
			return nil, fmt.Errorf("%q has no source or destination", line)
		}

		c.sources = args[:len(args)-1]
		c.dest = path.Clean(args[len(args)-1])
		copies = append(copies, c)
	}

	return copies, nil
}

// cutFirstWord returns the first whitespace-separated word of s and the rest of s with
// surrounding whitespace removed.
func cutFirstWord(s string) (string, string) {
	s = strings.TrimSpace(s)

	end := strings.IndexFunc(s, unicode.IsSpace)
	if end < 0 {
		return s, ""
	}

	return s[:end], strings.TrimSpace(s[end:])
}

// dockerfileLogicalLines splits stage text into instructions, joining lines that end in a
// backslash and dropping comment lines.
func dockerfileLogicalLines(stage string) []string {
	var lines []string
	var current string
	for _, line := range strings.Split(stage, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}

		if joined, ok := strings.CutSuffix(strings.TrimRight(line, " \t"), "\\"); ok {
			current += joined + " "
			continue
		}

		lines = append(lines, current+line)
		current = ""
	}

	if current != "" {
		lines = append(lines, current)
	}

	return lines
}
