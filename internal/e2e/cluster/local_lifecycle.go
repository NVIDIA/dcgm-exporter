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

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/capability"
	"github.com/NVIDIA/dcgm-exporter/internal/e2e/config"
	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
)

const (
	containerToolkitVersionLabel = "com.nvidia.dcgm-exporter.e2e.nvidia-container-toolkit.version"
	dockerFilterFlag             = "--filter"
	dockerDriverFlag             = "--driver"
	dockerLabelFlag              = "--label"
	k3dImageVolumeSuffix         = "-images"
)

// writeLocalKubeconfig writes the owned k3d cluster kubeconfig to the configured path.
func writeLocalKubeconfig(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	return runRequired(ctx, runner, w, "k3d_kubeconfig_write", e2eexec.Command{Name: "k3d", Args: []string{"kubeconfig", "write", cfg.ClusterName, "--output", cfg.Kubeconfig}})
}

// ensureNodeImage builds the local k3d node image when it is not already present.
func ensureNodeImage(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	inspect := runner.Run(ctx, e2eexec.Command{
		Name: "docker",
		Args: []string{
			"image", "inspect", cfg.NodeImage,
			"--format={{index .Config.Labels \"" + containerToolkitVersionLabel + "\"}}",
		},
	})
	if inspect.ExitCode == 0 && strings.TrimSpace(string(inspect.Stdout)) == cfg.ContainerToolkitVersion {
		fmt.Fprintf(w, "[e2e] local k3d node image ready: %s\n", cfg.NodeImage)
		return nil
	}
	if inspect.ExitCode == 0 {
		fmt.Fprintf(
			w,
			"[e2e] local k3d node image %s has Container Toolkit %q, want %q; rebuilding\n",
			cfg.NodeImage,
			strings.TrimSpace(string(inspect.Stdout)),
			cfg.ContainerToolkitVersion,
		)
	}
	if err := runRequired(ctx, runner, w, "docker_buildx_available", e2eexec.Command{Name: "docker", Args: []string{"buildx", "version"}}); err != nil {
		return fmt.Errorf("local k3d node image build requires Docker Buildx; rerun tests with --bootstrap=install or install docker-buildx: %w", err)
	}
	return runRequired(ctx, runner, w, "docker_build_k3d_node_image", e2eexec.Command{
		Name: "docker",
		Args: []string{
			"buildx", "build",
			"--load",
			"--file", filepath.Join(cfg.Root, "hack", "e2e-local-node.Dockerfile"),
			"--build-arg", "K3S_IMAGE=" + cfg.K3SImage,
			"--build-arg", "CUDA_IMAGE=" + cfg.CUDAImage,
			"--build-arg", "NVIDIA_CONTAINER_TOOLKIT_VERSION=" + cfg.ContainerToolkitVersion,
			"--tag", cfg.NodeImage,
			cfg.Root,
		},
	})
}

// localClusterExists reports whether k3d lists the named cluster.
func localClusterExists(ctx context.Context, runner e2eexec.Runner, name string) (bool, error) {
	result := runner.Run(ctx, e2eexec.Command{Name: "k3d", Args: []string{"cluster", "list"}})
	if result.ExitCode != 0 {
		return false, resultError("k3d cluster list", result)
	}
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 0 && fields[0] == name {
			return true, nil
		}
	}
	return false, nil
}

// localClusterMatchesDesiredState decides whether an existing cluster can be reused safely.
func localClusterMatchesDesiredState(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) (bool, error) {
	image := runner.Run(ctx, e2eexec.Command{Name: "docker", Args: []string{"inspect", "k3d-" + cfg.ClusterName + "-server-0", "--format={{.Config.Image}}"}})
	if image.ExitCode != 0 {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s has no inspectable server node; recreating\n", cfg.ClusterName)
		return false, nil
	}
	if got := strings.TrimSpace(string(image.Stdout)); got != cfg.NodeImage {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s node image is %s, want %s; recreating\n", cfg.ClusterName, got, cfg.NodeImage)
		return false, nil
	}
	nodes, err := localClusterDockerNodes(ctx, runner, cfg.ClusterName)
	if err != nil {
		return false, err
	}
	if gotServers := localClusterServerCount(nodes); gotServers != 1 {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s has %d servers, want 1; recreating\n", cfg.ClusterName, gotServers)
		return false, nil
	}
	if gotAgents := localClusterAgentCount(nodes); gotAgents != 0 {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s has %d agents, want 0; recreating\n", cfg.ClusterName, gotAgents)
		return false, nil
	}
	if !localClusterServerGPUConfigMatches(ctx, runner, cfg, nodes) {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s is missing the server GPU configuration; recreating\n", cfg.ClusterName)
		return false, nil
	}
	wantIPFamily := normalizedIPFamily(cfg)
	if wantIPFamily == "auto" {
		return true, nil
	}
	ipv6 := probeDualStackServices(ctx, runner, Config{Kubeconfig: cfg.Kubeconfig})
	if ipv6.Status == capability.StatusUnknown {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s service IP family check failed; recreating\n", cfg.ClusterName)
		return false, nil
	}
	hasIPv6 := ipv6.Status == capability.StatusSupported
	if hasIPv6 != (wantIPFamily == "dualstack") {
		fmt.Fprintf(w, "[e2e] existing k3d cluster %s service IP families are %q, want %s; recreating\n", cfg.ClusterName, ipv6.Evidence, normalizedIPFamily(cfg))
		return false, nil
	}
	return true, nil
}

// localClusterDockerNodes returns Docker container names for the k3d cluster nodes.
func localClusterDockerNodes(ctx context.Context, runner e2eexec.Runner, clusterName string) ([]string, error) {
	result := runner.Run(ctx, e2eexec.Command{Name: "docker", Args: []string{"ps", "-a", "--format", "{{.Names}}"}})
	if result.ExitCode != 0 {
		return nil, resultError("docker ps k3d nodes", result)
	}
	matches := []string{}
	pattern := regexp.MustCompile(`^k3d-` + regexp.QuoteMeta(clusterName) + `-(server|agent)-[0-9]+$`)
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		name := strings.TrimSpace(line)
		if pattern.MatchString(name) {
			matches = append(matches, name)
		}
	}
	return matches, nil
}

// localClusterAgentCount counts agent nodes among k3d Docker containers.
func localClusterAgentCount(nodes []string) int {
	count := 0
	for _, node := range nodes {
		if localClusterNodeRole(node) == "agent" {
			count++
		}
	}
	return count
}

// localClusterServerCount counts server nodes among k3d Docker containers.
func localClusterServerCount(nodes []string) int {
	count := 0
	for _, node := range nodes {
		if localClusterNodeRole(node) == "server" {
			count++
		}
	}
	return count
}

// localClusterNodeRole returns the role suffix k3d placed after the cluster name.
func localClusterNodeRole(node string) string {
	if strings.LastIndex(node, "-server-") > strings.LastIndex(node, "-agent-") {
		return "server"
	}
	if strings.LastIndex(node, "-agent-") >= 0 {
		return "agent"
	}
	return ""
}

// localClusterServerGPUConfigMatches verifies the server has the GPU configuration createLocalCluster applies.
func localClusterServerGPUConfigMatches(ctx context.Context, runner e2eexec.Runner, cfg LocalConfig, nodes []string) bool {
	for _, node := range nodes {
		if localClusterNodeRole(node) != "server" {
			continue
		}
		result := runner.Run(ctx, e2eexec.Command{
			Name: "docker",
			Args: []string{
				"exec",
				node,
				"sh",
				"-ec",
				`test -e /dev/nvidiactl && test "$NVIDIA_VISIBLE_DEVICES" = all && test "$NVIDIA_DRIVER_CAPABILITIES" = all`,
			},
		})
		if result.ExitCode != 0 {
			return false
		}
		if info, err := os.Stat(cfg.NvidiaCapabilitiesProbePath); err == nil && info.IsDir() {
			binds := runner.Run(ctx, e2eexec.Command{
				Name: "docker",
				Args: []string{
					"inspect",
					node,
					"--format={{range .HostConfig.Binds}}{{println .}}{{end}}",
				},
			})
			if binds.ExitCode != 0 || !strings.Contains(string(binds.Stdout), cfg.HostRootPath+":"+cfg.HostRootMount+":ro") {
				return false
			}
		}
		return true
	}
	return false
}

// validateLocalGPUAgentCount prevents k3d from assigning the host GPU request to agent nodes.
func validateLocalGPUAgentCount(value string) error {
	count, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("invalid k3d agent count %q: %w", value, err)
	}
	if count != 0 {
		return fmt.Errorf("local GPU k3d requires zero agents: k3d applies GPU requests to every node role")
	}
	return nil
}

// localCgroupV1Enabled checks the host cgroup version and chooses whether new k3d nodes need the cgroup-v1 kubelet setting.
func localCgroupV1Enabled(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) (bool, error) {
	// An unset mode means auto here: it only matches the node setting to the
	// host's cgroup version and changes nothing else.
	mode := cfg.CgroupV1
	if mode == "" {
		mode = config.FeatureAuto
	}
	parsed, err := config.ParseFeatureMode(string(mode))
	if err != nil {
		return false, fmt.Errorf("unsupported local k3d cgroup v1 mode %q", cfg.CgroupV1)
	}
	mode = parsed

	command := e2eexec.Command{Name: "stat", Args: []string{"-fc", "%T", "/sys/fs/cgroup"}}
	result := runner.Run(ctx, command)
	if result.ExitCode != 0 {
		return false, resultError(commandString(command), result)
	}

	output := string(result.Stdout)
	filesystem := strings.TrimSpace(output)
	switch filesystem {
	case "cgroup2fs":
		if mode == config.FeatureOn {
			fmt.Fprintln(w, "[e2e] local k3d cgroup v1: enabled (true; requested)")
			return true, nil
		}
		fmt.Fprintf(w, "[e2e] local k3d cgroup v1: disabled (%s; host uses cgroup v2)\n", mode)
		return false, nil
	case "tmpfs":
		switch mode {
		case config.FeatureAuto, config.FeatureOn:
			fmt.Fprintf(w, "[e2e] local k3d cgroup v1: enabled (%s)\n", mode)
			return true, nil
		case config.FeatureOff:
			return false, fmt.Errorf("local k3d cannot run on cgroup v1 when --k3d-cgroup-v1=false; rerun with --k3d-cgroup-v1=auto or --k3d-cgroup-v1=true")
		default:
			return false, fmt.Errorf("unsupported local k3d cgroup v1 mode %q", cfg.CgroupV1)
		}
	default:
		return false, fmt.Errorf("%s returned %q; expected cgroup2fs for cgroup v2 or tmpfs for cgroup v1", commandString(command), output)
	}
}

const (
	freshClusterOwnerLabel = "com.nvidia.dcgm-exporter.e2e.creation"
	k3dServerSelector      = "@server:*"
	k3dK3sArgFlag          = "--k3s-arg"
)

// cleanupFailedFreshCluster removes the cluster only if its server bears this creation's label.
// Before a server exists, it removes only a verified k3d tools container and
// the labeled resources allocated by this creation.
func cleanupFailedFreshCluster(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	cleanupCtx := context.WithoutCancel(ctx)
	identifyCtx, cancelIdentify := context.WithTimeout(cleanupCtx, 30*time.Second)
	filter := "label=" + freshClusterOwnerLabel + "=" + cfg.creationID
	command := e2eexec.Command{Name: "docker", Args: []string{"ps", "-aq", dockerFilterFlag, filter}}
	result := runner.Run(identifyCtx, command)
	cancelIdentify()

	var clusterErr error
	if result.ExitCode != 0 {
		clusterErr = resultError("identify partially created k3d server", result)
	} else if strings.TrimSpace(string(result.Stdout)) != "" {
		deleteCtx, cancelDelete := context.WithTimeout(cleanupCtx, 2*time.Minute)
		clusterErr = runRequired(deleteCtx, runner, w, "k3d_partial_cluster_delete", e2eexec.Command{
			Name: "k3d", Args: []string{"cluster", "delete", cfg.ClusterName},
		})
		cancelDelete()
	}

	return errors.Join(clusterErr, removeFreshNetwork(cleanupCtx, runner, w, cfg, filter), removeFreshImageVolume(cleanupCtx, runner, w, filter))
}

// removeFreshNetwork removes only networks bearing the creation label, using
// their IDs. It checks for the tools container before removing the network.
func removeFreshNetwork(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig, filter string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := e2eexec.Command{Name: "docker", Args: []string{"network", "ls", "-q", "--no-trunc", dockerFilterFlag, filter}}
	result := runner.Run(ctx, command)
	if result.ExitCode != 0 {
		return resultError("identify partially created k3d network", result)
	}

	ids := strings.Fields(string(result.Stdout))
	if len(ids) == 0 {
		return nil
	}

	var toolsErr error
	if len(ids) == 1 {
		toolsErr = removeFreshToolsContainer(ctx, runner, w, cfg, ids[0])
	}

	networkErr := runRequired(ctx, runner, w, "docker_remove_partial_k3d_network", e2eexec.Command{
		Name: "docker", Args: append([]string{"network", "rm"}, ids...),
	})
	return errors.Join(toolsErr, networkErr)
}

// removeFreshToolsContainer removes the exact k3d helper that uses this
// creation's network and image volume. k3d starts it without the server label.
func removeFreshToolsContainer(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig, networkID string) error {
	name := "k3d-" + cfg.ClusterName + "-tools"
	volume := "k3d-" + cfg.ClusterName + k3dImageVolumeSuffix
	list := e2eexec.Command{Name: "docker", Args: []string{
		"ps", "-aq", "--no-trunc",
		dockerFilterFlag, "name=^/" + regexp.QuoteMeta(name) + "$",
		dockerFilterFlag, "label=app=k3d",
		dockerFilterFlag, "label=k3d.cluster=" + cfg.ClusterName,
		dockerFilterFlag, "volume=" + volume,
	}}
	result := runner.Run(ctx, list)
	if result.ExitCode != 0 {
		return resultError("identify partially created k3d tools container", result)
	}

	containers := strings.Fields(string(result.Stdout))
	if len(containers) != 1 {
		return nil
	}

	if err := verifyFreshDockerResource(ctx, runner, "volume", volume, cfg.creationID); err != nil {
		return err
	}

	id := containers[0]
	inspect := e2eexec.Command{Name: "docker", Args: []string{
		"container", "inspect", id, "--format={{json .NetworkSettings.Networks}}",
	}}
	result = runner.Run(ctx, inspect)
	if result.ExitCode != 0 {
		return resultError("inspect partially created k3d tools container", result)
	}

	var networks map[string]struct{ NetworkID string }
	if err := json.Unmarshal(result.Stdout, &networks); err != nil {
		return fmt.Errorf("decode k3d tools container networks: %w", err)
	}

	// Before Docker starts the container, the network has a name but no ID.
	network, usesFreshNetwork := networks[cfg.NetworkName]
	if len(networks) != 1 || !usesFreshNetwork || (network.NetworkID != "" && network.NetworkID != networkID) {
		return fmt.Errorf("cannot verify network ownership of k3d tools container %q", name)
	}

	return runRequired(ctx, runner, w, "docker_remove_partial_k3d_tools", e2eexec.Command{
		Name: "docker", Args: []string{"container", "rm", "-f", id},
	})
}

// removeFreshImageVolume asks Docker to remove unused volumes with this creation label.
func removeFreshImageVolume(ctx context.Context, runner e2eexec.Runner, w io.Writer, filter string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := runRequired(ctx, runner, w, "docker_remove_partial_k3d_volume", e2eexec.Command{
		Name: "docker", Args: []string{"volume", "prune", "--all", "--force", dockerFilterFlag, filter},
	}); err != nil {
		return err
	}

	result := runner.Run(ctx, e2eexec.Command{Name: "docker", Args: []string{"volume", "ls", "-q", dockerFilterFlag, filter}})
	if result.ExitCode != 0 {
		return resultError("verify partial k3d image volume cleanup", result)
	}
	if remaining := strings.TrimSpace(string(result.Stdout)); remaining != "" {
		return fmt.Errorf("k3d image volume %q remains in use", remaining)
	}
	return nil
}

// prepareFreshImageVolume labels the image volume before k3d can allocate it without an owner.
func prepareFreshImageVolume(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	name := "k3d-" + cfg.ClusterName + k3dImageVolumeSuffix
	if err := runRequired(ctx, runner, w, "docker_create_k3d_image_volume", e2eexec.Command{
		Name: "docker", Args: []string{"volume", "create", dockerDriverFlag, "local", dockerLabelFlag, freshClusterOwnerLabel + "=" + cfg.creationID, dockerLabelFlag, "k3d.cluster=" + cfg.ClusterName, name},
	}); err != nil {
		return err
	}

	// Docker create returns an existing volume of the same name and driver without changing its labels.
	return verifyFreshDockerResource(ctx, runner, "volume", name, cfg.creationID)
}

// verifyFreshDockerResource rejects a resource another caller created between preflight and allocation.
func verifyFreshDockerResource(ctx context.Context, runner e2eexec.Runner, kind, name, creationID string) error {
	result := runner.Run(ctx, e2eexec.Command{
		Name: "docker", Args: []string{kind, "inspect", name, "--format={{index .Labels " + strconv.Quote(freshClusterOwnerLabel) + "}}"},
	})
	if result.ExitCode != 0 {
		return resultError("verify fresh Docker "+kind+" ownership", result)
	}
	if strings.TrimSpace(string(result.Stdout)) != creationID {
		return fmt.Errorf("fresh k3d setup conflicts with Docker %s %q; choose unused cluster and network names", kind, name)
	}
	return nil
}

// createLocalCluster creates the GPU-enabled k3d cluster with the requested IP-family and cgroup-v1 settings.
func createLocalCluster(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig, allowCgroupV1 bool) error {
	args := []string{
		"cluster", "create", cfg.ClusterName,
		"--image", cfg.NodeImage,
		"--kubeconfig-update-default=false",
		"--agents", cfg.Agents,
		"--gpus", cfg.GPUs,
		"--wait",
		k3dK3sArgFlag, "--disable=traefik" + k3dServerSelector,
		k3dK3sArgFlag, "--disable=metrics-server" + k3dServerSelector,
	}
	if allowCgroupV1 {
		args = append(
			args,
			k3dK3sArgFlag, "--kubelet-arg=fail-cgroupv1=false"+k3dServerSelector,
		)
	}
	appendIPFamilyArgs(&args, cfg)
	args = append(
		args,
		"--env", "NVIDIA_VISIBLE_DEVICES=all"+k3dServerSelector,
		"--env", "NVIDIA_DRIVER_CAPABILITIES=all"+k3dServerSelector,
	)
	if info, err := os.Stat(cfg.NvidiaCapabilitiesProbePath); err == nil && info.IsDir() {
		args = append(
			args,
			"--volume", cfg.HostRootPath+":"+cfg.HostRootMount+":ro"+k3dServerSelector,
		)
	}
	timeout := parseDuration(cfg.WaitTimeout, 10*time.Minute)
	if cfg.creationID != "" {
		// The load balancer makes an unscoped k3d runtime label ambiguous.
		args = append(args, "--runtime-label", freshClusterOwnerLabel+"="+cfg.creationID+k3dServerSelector, "--timeout", timeout.String())
		// Let k3d roll back before the runner stops the process at its outer deadline.
		timeout += 30 * time.Second
	}
	createCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runRequired(createCtx, runner, w, "k3d_cluster_create", e2eexec.Command{Name: "k3d", Args: args}); err != nil {
		if errors.Is(createCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("k3d cluster creation timed out after %s: %w", timeout, err)
		}
		return err
	}
	return nil
}

// checkFreshLocalResourceNames rejects collisions whose prior owner is unknown.
func checkFreshLocalResourceNames(ctx context.Context, runner e2eexec.Runner, cfg LocalConfig) error {
	for _, resource := range []struct{ kind, name string }{
		{"network", cfg.NetworkName},
		{"volume", "k3d-" + cfg.ClusterName + k3dImageVolumeSuffix},
	} {
		if resource.name == "" {
			continue
		}
		exists, err := dockerResourceExists(ctx, runner, resource.kind, resource.name)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("fresh k3d cluster %q conflicts with Docker %s %q; choose unused cluster and network names", cfg.ClusterName, resource.kind, resource.name)
		}
	}
	return nil
}

// cleanupStaleLocalK3DResources removes orphaned Docker resources that block k3d recreation.
func cleanupStaleLocalK3DResources(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	var errs []error
	if cfg.NetworkName != "" {
		exists, err := dockerResourceExists(ctx, runner, "network", cfg.NetworkName)
		errs = append(errs, err)
		if err == nil && exists {
			if err := runRequired(ctx, runner, w, "docker_remove_stale_k3d_network", e2eexec.Command{Name: "docker", Args: []string{"network", "rm", cfg.NetworkName}}); err != nil {
				errs = append(errs, err)
			}
		}
	}
	volumeName := "k3d-" + cfg.ClusterName + k3dImageVolumeSuffix
	exists, err := dockerResourceExists(ctx, runner, "volume", volumeName)
	errs = append(errs, err)
	if err == nil && exists {
		if err := runRequired(ctx, runner, w, "docker_remove_stale_k3d_volume", e2eexec.Command{Name: "docker", Args: []string{"volume", "rm", volumeName}}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dockerResourceExists reports whether an owned Docker resource exists without hiding inspect failures.
func dockerResourceExists(ctx context.Context, runner e2eexec.Runner, resource, name string) (bool, error) {
	command := e2eexec.Command{Name: "docker", Args: []string{resource, "inspect", name}}
	result := runner.Run(ctx, command)
	if result.ExitCode == 0 {
		return true, nil
	}
	if dockerResourceNotFound(resource, name, result) {
		return false, nil
	}
	return false, resultError(commandString(command), result)
}

// dockerResourceNotFound recognizes Docker's explicit missing network and volume diagnostics.
func dockerResourceNotFound(resource, name string, result e2eexec.Result) bool {
	output := strings.ToLower(string(result.Stdout) + string(result.Stderr))
	name = strings.ToLower(name)
	switch resource {
	case "network":
		return strings.Contains(output, "no such network") || strings.Contains(output, "network "+name+" not found")
	case "volume":
		return strings.Contains(output, "no such volume") || strings.Contains(output, "volume "+name+" not found")
	default:
		return false
	}
}

// appendIPFamilyArgs adds k3d network arguments for dual-stack clusters.
func appendIPFamilyArgs(args *[]string, cfg LocalConfig) {
	switch normalizedIPFamily(cfg) {
	case "ipv4":
		if cfg.creationID != "" {
			*args = append(*args, "--network", cfg.NetworkName)
		}
		return
	case "dualstack":
		*args = append(
			*args,
			"--network", cfg.NetworkName,
			k3dK3sArgFlag, "--cluster-cidr="+cfg.IPv4ClusterCIDR+","+cfg.IPv6ClusterCIDR+k3dServerSelector,
			k3dK3sArgFlag, "--service-cidr="+cfg.IPv4ServiceCIDR+","+cfg.IPv6ServiceCIDR+k3dServerSelector,
			k3dK3sArgFlag, "--flannel-ipv6-masq"+k3dServerSelector,
		)
	}
}

// normalizedIPFamily preserves auto selection and maps ipv6 to the dual-stack setup.
func normalizedIPFamily(cfg LocalConfig) string {
	switch strings.ToLower(strings.TrimSpace(cfg.IPFamily)) {
	case "", "auto":
		return "auto"
	case "ipv4":
		return "ipv4"
	case "ipv6", "dualstack":
		return "dualstack"
	default:
		return strings.ToLower(strings.TrimSpace(cfg.IPFamily))
	}
}

var errDockerIPv6Unavailable = errors.New("docker bridge IPv6 is unavailable")

// resolveLocalIPFamily chooses the network mode for a new local cluster.
func resolveLocalIPFamily(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) (LocalConfig, error) {
	switch normalizedIPFamily(cfg) {
	case "ipv4":
		cfg.IPFamily = "ipv4"
		return cfg, ensureFreshIPv4Network(ctx, runner, w, cfg)
	case "dualstack":
		if err := ensureDualStackNetwork(ctx, runner, w, cfg); err != nil {
			return LocalConfig{}, err
		}
		cfg.IPFamily = "dualstack"
		return cfg, nil
	case "auto":
		err := ensureDualStackNetwork(ctx, runner, w, cfg)
		switch {
		case err == nil:
			cfg.IPFamily = "dualstack"
			fmt.Fprintln(w, "[e2e] local k3d network mode: dualstack")
			return cfg, nil
		case errors.Is(err, errDockerIPv6Unavailable):
			cfg.IPFamily = "ipv4"
			fmt.Fprintln(w, "[e2e] WARN Docker bridge IPv6 is unavailable; using IPv4 for the local k3d cluster")
			return cfg, ensureFreshIPv4Network(ctx, runner, w, cfg)
		default:
			return LocalConfig{}, err
		}
	default:
		return LocalConfig{}, fmt.Errorf("unsupported local k3d IP family %q", cfg.IPFamily)
	}
}

// ensureFreshIPv4Network creates a labeled bridge for fresh runs. Other IPv4 runs let k3d create it.
func ensureFreshIPv4Network(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	if cfg.creationID == "" {
		return nil
	}
	args := []string{"network", "create", dockerDriverFlag, "bridge", dockerLabelFlag, freshClusterOwnerLabel + "=" + cfg.creationID, cfg.NetworkName}
	if err := runRequired(ctx, runner, w, "docker_create_ipv4_network", e2eexec.Command{Name: "docker", Args: args}); err != nil {
		return err
	}
	return verifyFreshDockerResource(ctx, runner, "network", cfg.NetworkName, cfg.creationID)
}

// ensureDualStackNetwork creates the Docker network used by dual-stack k3d clusters.
func ensureDualStackNetwork(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg LocalConfig) error {
	exists, err := dockerResourceExists(ctx, runner, "network", cfg.NetworkName)
	if err != nil {
		return err
	}
	if exists {
		if cfg.creationID != "" {
			return fmt.Errorf("fresh k3d setup conflicts with Docker network %q; choose unused cluster and network names", cfg.NetworkName)
		}
		inspect := runner.Run(ctx, e2eexec.Command{
			Name: "docker",
			Args: []string{"network", "inspect", cfg.NetworkName, "--format={{.EnableIPv6}}"},
		})
		if inspect.ExitCode != 0 {
			return resultError("inspect Docker network IPv6 capability", inspect)
		}
		if !strings.EqualFold(strings.TrimSpace(string(inspect.Stdout)), "true") {
			return fmt.Errorf("%w: existing Docker network %s does not have IPv6 enabled", errDockerIPv6Unavailable, cfg.NetworkName)
		}
		return nil
	}
	args := []string{
		"network", "create",
		dockerDriverFlag, "bridge",
		"--ipv6",
		"--subnet", cfg.DockerIPv4Subnet,
		"--gateway", cfg.DockerIPv4Gateway,
		"--subnet", cfg.DockerIPv6Subnet,
		"--gateway", cfg.DockerIPv6Gateway,
	}
	if cfg.creationID != "" {
		args = append(args, dockerLabelFlag, freshClusterOwnerLabel+"="+cfg.creationID)
	}
	args = append(args, cfg.NetworkName)
	err = runRequired(ctx, runner, w, "docker_create_dualstack_network", e2eexec.Command{Name: "docker", Args: args})
	if err != nil && dockerIPv6Unavailable(err.Error()) {
		return fmt.Errorf("%w: %v", errDockerIPv6Unavailable, err)
	}
	if err == nil && cfg.creationID != "" {
		return verifyFreshDockerResource(ctx, runner, "network", cfg.NetworkName, cfg.creationID)
	}
	return err
}

// dockerIPv6Unavailable recognizes Docker errors caused by missing host IPv6 support.
func dockerIPv6Unavailable(output string) bool {
	output = strings.ToLower(output)
	for _, text := range []string{
		"cannot read ipv6 setup for bridge",
		"ipv6 is not enabled on this system",
		"address family not supported by protocol",
		"protocol not available",
	} {
		if strings.Contains(output, text) {
			return true
		}
	}
	return false
}
