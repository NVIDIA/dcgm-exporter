//go:build container

/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package container

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
)

// ownedContainerSet records only containers created by this test process. It
// deliberately has no discovery path: a matching Docker name does not prove
// another invocation is safe to stop or remove.
type ownedContainerSet struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

// add records a container ID immediately after this test process creates it,
// making later cleanup unable to select a similarly named external container.
func (s *ownedContainerSet) add(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string]struct{}{}
	}
	s.ids[id] = struct{}{}
}

// remove forgets an owned container after this test process has cleaned it up.
func (s *ownedContainerSet) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

// snapshot returns the containers this process created so cleanup can operate
// only on explicit ownership records.
func (s *ownedContainerSet) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.ids))
	for id := range s.ids {
		ids = append(ids, id)
	}
	return ids
}

var (
	suiteOwnedContainers  ownedContainerSet
	containerNameSequence atomic.Uint64
)

// testContainerName makes Docker names unique across concurrent test processes.
func testContainerName(role string) string {
	return fmt.Sprintf(
		"dcgm-exporter-test-%s-%d-%d-%d",
		role,
		os.Getpid(),
		containerNameSequence.Add(1),
		time.Now().UnixNano(),
	)
}

// dockerAvailable reports whether the Docker CLI can reach a running daemon.
func dockerAvailable() bool {
	cmd := exec.Command("docker", "version")
	err := cmd.Run()
	return err == nil
}

// getFreePort finds and returns an available TCP port.
func getFreePort() (int, error) {
	addr, err := net.ResolveTCPAddr("tcp", net.JoinHostPort(localLoopbackHost, "0"))
	if err != nil {
		return 0, err
	}

	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return 0, err
	}
	defer listener.Close()

	return listener.Addr().(*net.TCPAddr).Port, nil
}

// imageExists checks whether a container image is already present locally.
func imageExists(ctx context.Context, imageName string) (bool, error) {
	cmd := exec.CommandContext(ctx, "docker", "image", "inspect", imageName)
	fmt.Printf("→ Checking image: %s\n", imageName)
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			if os.Getenv("E2E_REQUIRE_CONTAINER_IMAGES") != "1" {
				fmt.Printf("  ✗ Image not found\n")
				return false, nil
			}
			return pullImage(ctx, imageName)
		}
		return false, err
	}
	fmt.Printf("  ✓ Image exists\n")
	return true, nil
}

// pullImage pulls a required image, treats a missing host architecture as unavailable, and returns other Docker errors.
func pullImage(ctx context.Context, imageName string) (bool, error) {
	fmt.Printf("  → Pulling required image\n")
	cmd := exec.CommandContext(ctx, "docker", "pull", imageName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if imagePullUnavailableForPlatform(output) {
			fmt.Printf("  ✗ Image is not published for this host architecture\n")
			return false, nil
		}
		fmt.Printf("  ✗ Image pull failed\n")
		return false, fmt.Errorf("pull image %s: %w (output: %s)", imageName, err, strings.TrimSpace(string(output)))
	}
	fmt.Printf("  ✓ Image pulled\n")
	return true, nil
}

// runLshwJSON runs the distroless image's lshw binary and returns its JSON output.
func runLshwJSON(ctx context.Context, imageName string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm",
		"--entrypoint", "/usr/bin/lshw",
		imageName,
		"-json")

	stdout, err := cmd.Output()
	stderr := ""
	if exitErr, ok := err.(*exec.ExitError); ok {
		stderr = string(exitErr.Stderr)
	}
	if err != nil {
		return string(stdout), fmt.Errorf("failed to run /usr/bin/lshw -json: %w (stderr: %s)",
			err, strings.TrimSpace(stderr))
	}

	return string(stdout), nil
}

// imageHasRegularFile checks whether a path resolves to a regular file in the image.
// It runs the image's shell and needs no GPU.
func imageHasRegularFile(ctx context.Context, imageName, path string) (bool, error) {
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm",
		"--entrypoint", "/usr/bin/sh",
		imageName,
		"-c", `test -f "$1"`, "sh", path)

	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check %s in %s: %w (output: %s)", path, imageName, err, strings.TrimSpace(string(output)))
	}

	return true, nil
}

// startContainer starts an exporter with GPU access and the supplied Docker options.
func startContainer(ctx context.Context, imageName string, port int, dockerOptions ...string) (string, error) {
	containerName := testContainerName("exporter")
	DeferCleanup(removeTestContainer, containerName)

	args := []string{
		"run", "-d", "--gpus", "all", "--net", "host",
		// Share the host UTS namespace so the exporter reports the host name.
		"--uts", "host", "-e", "DCGM_EXPORTER_DEBUG=true", "--name", containerName,
	}
	args = append(args, dockerOptions...)
	args = append(args, imageName, "-a", fmt.Sprintf(":%d", port))

	fmt.Printf("→ Starting container: %s\n", imageName)
	fmt.Printf("  docker %s\n", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, "docker", args...)

	output, err := cmd.Output()
	if err != nil {
		stderr := ""
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = string(exitErr.Stderr)
		}
		fmt.Printf("  ✗ Failed to start: %s\n", stderr)
		return "", fmt.Errorf("failed to start container: %w (stderr: %s)", err, stderr)
	}

	containerID := strings.TrimSpace(string(output))
	suiteOwnedContainers.add(containerID)
	fmt.Printf("  ✓ Container started: %s\n", containerID[:12])

	// Wait a moment and check if container is still running (quick failure detection)
	time.Sleep(2 * time.Second)
	if !containerIsRunning(ctx, containerID) {
		logs, _ := getContainerLogs(ctx, containerID)
		fmt.Printf("  ✗ Container exited immediately!\n")
		fmt.Printf("  📋 Container logs:\n%s\n", logs)
		return containerID, fmt.Errorf("container exited immediately after start")
	}

	return containerID, nil
}

// containerIsRunning reports whether Docker still considers the container active.
func containerIsRunning(ctx context.Context, containerID string) bool {
	cmd := exec.CommandContext(ctx, "docker", "inspect",
		"-f", "{{.State.Running}}", containerID)
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(output)) == "true"
}

// getContainerLogs returns the stdout stream from a container's Docker logs.
func getContainerLogs(ctx context.Context, containerID string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "logs", containerID)
	output, err := cmd.Output()
	return string(output), err
}

// stopContainer stops a container with the requested graceful shutdown timeout.
func stopContainer(ctx context.Context, containerID string, timeout time.Duration) error {
	timeoutSecs := int(timeout.Seconds())
	fmt.Printf("→ Stopping container: %s (timeout: %ds)\n", containerID[:12], timeoutSecs)
	cmd := exec.CommandContext(ctx, "docker", "stop", "-t", fmt.Sprintf("%d", timeoutSecs), containerID)
	err := cmd.Run()
	if err != nil {
		fmt.Printf("  ✗ Failed to stop\n")
	} else {
		fmt.Printf("  ✓ Container stopped\n")
	}
	return err
}

// cleanupContainer removes one test container and waits briefly for GPU handles to drain.
func cleanupContainer(_ context.Context, containerID string) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fmt.Printf("→ Cleaning up container: %s\n", containerID[:12])
	_ = exec.CommandContext(cleanupCtx, "docker", "stop", "-t", "5", containerID).Run()
	cmd := exec.CommandContext(cleanupCtx, "docker", "rm", "-f", containerID)
	err := cmd.Run()
	if err != nil {
		fmt.Printf("  ✗ Failed to cleanup\n")
		return err
	}
	suiteOwnedContainers.remove(containerID)

	fmt.Printf("  ✓ Container removed\n")
	fmt.Printf("  ⏳ Waiting for GPU to be released...\n")

	// Wait for GPU to be fully released by checking nvidia-smi
	// This ensures DCGM has released the GPU before the next test
	gpuReleased := false
	for i := 0; i < 10; i++ { // Try for up to 10 seconds
		cmd := exec.CommandContext(cleanupCtx, "nvidia-smi", "--query-compute-apps=pid", "--format=csv,noheader")
		output, err := cmd.Output()
		if err == nil && len(strings.TrimSpace(string(output))) == 0 {
			gpuReleased = true
			fmt.Printf("  ✓ GPU released\n")
			break
		}
		time.Sleep(1 * time.Second)
	}

	if !gpuReleased {
		fmt.Printf("  ⚠ GPU may still have processes, continuing anyway\n")
	}

	return nil
}

// removeLeftoverTestContainers removes containers with the documented test-name
// prefix before the suite starts, so a killed earlier run cannot keep holding
// the GPU. The prefix is the accepted ownership rule for this suite.
func removeLeftoverTestContainers(ctx context.Context) {
	fmt.Printf("→ Cleaning up leftover dcgm-exporter-test containers...\n")
	_ = exec.CommandContext(ctx, "sh", "-c",
		"docker ps --filter 'name=dcgm-exporter-test-' --format '{{.ID}}' | xargs -r docker stop -t 5").Run()
	output, err := exec.CommandContext(ctx, "sh", "-c",
		"docker ps -a --filter 'name=dcgm-exporter-test-' --format '{{.ID}}' | xargs -r docker rm -f").CombinedOutput()
	if err != nil || len(output) == 0 {
		return
	}
	fmt.Printf("  ✓ Removed containers: %s\n", strings.TrimSpace(string(output)))
	fmt.Printf("  ⏳ Waiting for GPU to be released...\n")
	for i := 0; i < 10; i++ {
		output, err := exec.CommandContext(ctx, "nvidia-smi", "--query-compute-apps=pid", "--format=csv,noheader").Output()
		if err == nil && len(strings.TrimSpace(string(output))) == 0 {
			fmt.Printf("  ✓ GPU released\n")
			return
		}
		time.Sleep(1 * time.Second)
	}
}

// cleanupTestContainers removes only containers this test process created.
func cleanupTestContainers(ctx context.Context) {
	for _, id := range suiteOwnedContainers.snapshot() {
		if err := cleanupContainer(ctx, id); err != nil {
			fmt.Printf("  ✗ Failed to cleanup owned container %s: %v\n", id, err)
		}
	}
}
