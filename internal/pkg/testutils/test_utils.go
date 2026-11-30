/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package testutils

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	v1 "k8s.io/kubelet/pkg/apis/podresources/v1"

	mockdeviceinfo "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
)

// MockReader supplies no bytes and a configured error for random-input failures.
type MockReader struct {
	Err error
}

// Read returns the configured result without filling the destination.
func (r *MockReader) Read(_ []byte) (n int, err error) {
	return 0, r.Err
}

// RequireLinux skips a test whose platform-specific behavior requires Linux.
func RequireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("Test is not supported on %q", runtime.GOOS)
	}
}

// MockGPUDeviceInfo builds a GPU inventory with the supplied instance hierarchy.
func MockGPUDeviceInfo(
	ctrl *gomock.Controller, gpuCount int, gpuToGpuInstanceInfos map[int][]deviceinfo.GPUInstanceInfo,
) *mockdeviceinfo.MockProvider {
	mockSystemInfo := mockdeviceinfo.NewMockProvider(ctrl)

	mockGPUs := make([]deviceinfo.GPUInfo, 0)

	for i := range gpuCount {
		gpuInfo := deviceinfo.GPUInfo{}
		gpuInfo.DeviceInfo.GPU = uint(i)

		if gpuInstanceInfos, exist := gpuToGpuInstanceInfos[i]; exist {
			gpuInfo.GPUInstances = gpuInstanceInfos
		}

		mockGPUs = append(mockGPUs, gpuInfo)
		mockSystemInfo.EXPECT().GPU(uint(i)).Return(gpuInfo).AnyTimes()
	}

	mockSystemInfo.EXPECT().GPUCount().Return(uint(gpuCount)).AnyTimes()
	mockSystemInfo.EXPECT().GPUs().Return(mockGPUs).AnyTimes()
	mockSystemInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()

	return mockSystemInfo
}

// MockMIGDeviceInfo returns a GPU topology with MIG and plain GPUs:
//   - GPU 7 ("GPU-seven") with GPU instance 7 (NVML ID 3, compute instances 7
//     and 22 with NVML IDs 0 and 1) and GPU instance 8 (NVML ID 4, compute
//     instance 23 with NVML ID 2);
//   - GPU 9 ("GPU-nine") without MIG.
//
// options selects which of these entities are monitored.
func MockMIGDeviceInfo(ctrl *gomock.Controller, options appconfig.DeviceOptions) *mockdeviceinfo.MockProvider {
	info := mockdeviceinfo.NewMockProvider(ctrl)
	info.EXPECT().InfoType().Return(dcgm.FE_GPU).AnyTimes()
	info.EXPECT().GOpts().Return(options).AnyTimes()
	info.EXPECT().GPUCount().Return(uint(2)).AnyTimes()
	info.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{GPU: 7, UUID: "GPU-seven"},
		GPUInstances: []deviceinfo.GPUInstanceInfo{
			{EntityId: 7, ProfileName: "selected-profile", Info: dcgm.MigEntityInfo{NvmlInstanceId: 3}, ComputeInstances: []deviceinfo.ComputeInstanceInfo{
				{EntityId: 7, InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 0}},
				{EntityId: 22, InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 1}},
			}},
			{EntityId: 8, Info: dcgm.MigEntityInfo{NvmlInstanceId: 4}, ComputeInstances: []deviceinfo.ComputeInstanceInfo{
				{EntityId: 23, InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 2}},
			}},
		},
	}).AnyTimes()
	info.EXPECT().GPU(uint(1)).Return(deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: 9, UUID: "GPU-nine"}}).AnyTimes()
	return info
}

// MockCPUDeviceInfo supplies CPU topology and exact parent/core watch membership.
func MockCPUDeviceInfo(
	ctrl *gomock.Controller, cpuCount int, cpuToCores map[int][]uint, watchedCPUs map[uint]bool,
	watchedCores map[WatchedEntityKey]bool, infoType dcgm.Field_Entity_Group,
) *mockdeviceinfo.MockProvider {
	mockSystemInfo := mockdeviceinfo.NewMockProvider(ctrl)

	mockCPUs := make([]deviceinfo.CPUInfo, 0)

	for i := range cpuCount {
		cpuInfo := deviceinfo.CPUInfo{}
		cpuInfo.EntityId = uint(i)

		if cores, exist := cpuToCores[i]; exist {
			cpuInfo.Cores = []uint{}

			for _, core := range cores {
				cpuInfo.Cores = append(cpuInfo.Cores, core)

				mockSystemInfo.EXPECT().IsCoreWatched(core,
					uint(i)).Return(watchedCores[WatchedEntityKey{uint(i), core}]).AnyTimes()
			}
		}

		mockSystemInfo.EXPECT().IsCPUWatched(cpuInfo.EntityId).Return(watchedCPUs[cpuInfo.EntityId]).AnyTimes()
		mockSystemInfo.EXPECT().CPU(uint(i)).Return(cpuInfo).AnyTimes()

		mockCPUs = append(mockCPUs, cpuInfo)
	}

	mockSystemInfo.EXPECT().CPUs().Return(mockCPUs).AnyTimes()
	mockSystemInfo.EXPECT().InfoType().Return(infoType).AnyTimes()

	return mockSystemInfo
}

// MockSwitchDeviceInfo supplies switch/link topology and watch membership without GPUs.
func MockSwitchDeviceInfo(
	ctrl *gomock.Controller, switchCount int, switchToNvLinks map[int][]dcgm.NvLinkStatus,
	watchedSwitches map[uint]bool, watchedLinks map[WatchedEntityKey]bool, infoType dcgm.Field_Entity_Group,
) *mockdeviceinfo.MockProvider {
	mockSystemInfo := mockdeviceinfo.NewMockProvider(ctrl)

	mockSwitches := make([]deviceinfo.SwitchInfo, 0)

	for i := range switchCount {
		switchInfo := deviceinfo.SwitchInfo{}
		switchInfo.EntityId = uint(i)

		if nvLinks, exist := switchToNvLinks[i]; exist {
			switchInfo.NvLinks = []dcgm.NvLinkStatus{}

			for _, nvLink := range nvLinks {
				nvLink.ParentId = uint(i)
				nvLink.ParentType = dcgm.FE_SWITCH
				switchInfo.NvLinks = append(switchInfo.NvLinks, nvLink)

				mockSystemInfo.EXPECT().IsLinkWatched(nvLink.Index,
					uint(i)).Return(watchedLinks[WatchedEntityKey{uint(i), nvLink.Index}]).AnyTimes()
			}
		}

		mockSystemInfo.EXPECT().IsSwitchWatched(switchInfo.EntityId).Return(watchedSwitches[switchInfo.EntityId]).AnyTimes()
		mockSystemInfo.EXPECT().Switch(uint(i)).Return(switchInfo).AnyTimes()

		mockSwitches = append(mockSwitches, switchInfo)
	}

	mockSystemInfo.EXPECT().Switches().Return(mockSwitches).AnyTimes()
	mockSystemInfo.EXPECT().InfoType().Return(infoType).AnyTimes()
	// Link discovery may also query GPU inventory; this fixture has only switches.
	mockSystemInfo.EXPECT().GPUs().Return([]deviceinfo.GPUInfo{}).AnyTimes()
	mockSystemInfo.EXPECT().GPUCount().Return(uint(0)).AnyTimes()

	return mockSystemInfo
}

// GetStructPrivateFieldValue reads an unexported field from an addressable struct.
// The caller supplies a pointer and a type T matching that field's storage.
func GetStructPrivateFieldValue[T any](t *testing.T, v any, fieldName string) T {
	t.Helper()
	var result T
	value := reflect.ValueOf(v)
	if value.Kind() == reflect.Ptr {
		value = value.Elem()
	}

	if value.Kind() != reflect.Struct {
		t.Errorf("The type %s is not stuct", value.Type())
		return result
	}

	fieldVal := value.FieldByName(fieldName)

	if !fieldVal.IsValid() {
		t.Errorf("The field %s is invalid for the %s type", fieldName, value.Type())
		return result
	}

	fieldPtr := unsafe.Pointer(fieldVal.UnsafeAddr())

	// Cast the field pointer to a pointer of the correct type
	realPtr := (*T)(fieldPtr)

	return *realPtr
}

// CreateTmpDir creates a fixture directory and returns a callback that removes it.
func CreateTmpDir(t *testing.T) (string, func()) {
	path, err := os.MkdirTemp("", "dcgm-exporter")
	require.NoError(t, err)

	return path, func() {
		require.NoError(t, os.RemoveAll(path))
	}
}

// MockPodResourcesServer exposes synthetic kubelet allocations for configured GPU IDs.
type MockPodResourcesServer struct {
	v1.UnimplementedPodResourcesListerServer
	resourceName string
	gpus         []string
}

// NewMockPodResourcesServer binds a synthetic allocation service to its resource and IDs.
func NewMockPodResourcesServer(resourceName string, gpus []string) *MockPodResourcesServer {
	return &MockPodResourcesServer{
		resourceName: resourceName,
		gpus:         gpus,
	}
}

// List reports one synthetic pod and container for each configured GPU ID.
func (s *MockPodResourcesServer) List(
	ctx context.Context, req *v1.ListPodResourcesRequest,
) (*v1.ListPodResourcesResponse, error) {
	podResources := make([]*v1.PodResources, len(s.gpus))

	for i, gpu := range s.gpus {
		podResources[i] = &v1.PodResources{
			Name:      fmt.Sprintf("gpu-pod-%d", i),
			Namespace: "default",
			Containers: []*v1.ContainerResources{
				{
					Name: "default",
					Devices: []*v1.ContainerDevices{
						{
							ResourceName: s.resourceName,
							DeviceIds:    []string{gpu},
						},
					},
				},
			},
		}
	}

	return &v1.ListPodResourcesResponse{
		PodResources: podResources,
	}, nil
}

// Get reports all configured GPU IDs on the first synthetic pod.
func (s *MockPodResourcesServer) Get(
	ctx context.Context, req *v1.GetPodResourcesRequest,
) (*v1.GetPodResourcesResponse, error) {
	return &v1.GetPodResourcesResponse{
		PodResources: &v1.PodResources{
			Name:      "gpu-pod-0",
			Namespace: "default",
			Containers: []*v1.ContainerResources{
				{
					Name: "default",
					Devices: []*v1.ContainerDevices{
						{
							ResourceName: s.resourceName,
							DeviceIds:    s.gpus,
						},
					},
				},
			},
		},
	}, nil
}

// GetAllocatableResources reports the configured IDs as node-allocatable devices.
func (s *MockPodResourcesServer) GetAllocatableResources(
	ctx context.Context, req *v1.AllocatableResourcesRequest,
) (*v1.AllocatableResourcesResponse, error) {
	return &v1.AllocatableResourcesResponse{
		Devices: []*v1.ContainerDevices{
			{
				ResourceName: s.resourceName,
				DeviceIds:    s.gpus,
			},
		},
	}, nil
}

// StartMockServer serves a Unix socket until its returned stop callback runs.
// The serving goroutine reports unexpected failures; the callback waits for its exit.
func StartMockServer(t *testing.T, server *grpc.Server, socket string) func() {
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)

	stopped := make(chan interface{})

	go func() {
		err := server.Serve(l)
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			assert.NoError(t, err)
		}
		close(stopped)
	}()

	return func() {
		server.Stop()
		select {
		case <-stopped:
			return
		case <-time.After(1 * time.Second):
			t.Fatal("Failed waiting for gRPC server to stop.")
		}
	}
}

// FieldType selects data fields, function fields, or both during fixture inspection.
type FieldType int

const (
	Fields FieldType = iota
	Functions
	All
)

// GetFields reads selected data or function fields from a struct.
// Pass an addressable struct pointer when reading unexported fields.
func GetFields(input interface{}, fieldType FieldType) map[string]interface{} {
	result := make(map[string]interface{})
	val := reflect.ValueOf(input)

	if val.Kind() == reflect.Ptr {
		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		return result
	}

	typ := val.Type()

	for i := 0; i < val.NumField(); i++ {
		field := val.Field(i)
		fieldTyp := typ.Field(i)

		// Determine if the field should be included based on the specified field type
		includeField := false
		switch fieldType {
		case Fields:
			includeField = field.Kind() != reflect.Func
		case Functions:
			includeField = field.Kind() == reflect.Func
		case All:
			includeField = true
		}

		if !includeField {
			continue
		}

		// Access unexported fields
		if !field.CanInterface() {
			field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
		}

		result[fieldTyp.Name] = field.Interface()
	}

	return result
}

// StrToByteArray copies a string into a zero-padded DCGM text-value fixture.
func StrToByteArray(str string) [4096]byte {
	var byteArray [4096]byte
	copy(byteArray[:], str)
	return byteArray
}
