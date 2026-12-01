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

package collector

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	mockdeviceinfo "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/deviceinfo"
	mockdevicewatcher "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmerrors"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/signalcatalog"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
)

// TestToMetric converts one GPU temperature sample and checks the value, UUID and PCI bus ID on the single
// metric, and that blanks in the model name become dashes only when that option is on.
func TestToMetric(t *testing.T) {
	fieldValue := [4096]byte{}
	fieldValue[0] = 42
	mi := devicemonitoring.Info{
		DeviceInfo: dcgm.Device{
			UUID: "fake0",
			Identifiers: dcgm.DeviceIdentifiers{
				Model: "NVIDIA T400 4GB",
			},
			PCI: dcgm.PCIInfo{
				BusID: "00000000:0000:0000.0",
			},
		},
	}
	values := []dcgm.FieldValue_v1{
		{
			FieldID:   150,
			FieldType: dcgm.DCGM_FT_INT64,
			Value:     fieldValue,
		},
	}

	c := []counters.Counter{
		{
			FieldID:   150,
			FieldName: "DCGM_FI_DEV_GPU_TEMP",
			PromType:  "gauge",
			Help:      "Temperature Help info",
		},
	}

	// testCase pairs the model-name spacing option with its expected label value.
	type testCase struct {
		replaceBlanksInModelName bool
		expectedGPUModelName     string
	}

	testCases := []testCase{
		{
			replaceBlanksInModelName: true,
			expectedGPUModelName:     "NVIDIA-T400-4GB",
		},
		{
			replaceBlanksInModelName: false,
			expectedGPUModelName:     "NVIDIA T400 4GB",
		},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("When replaceBlanksInModelName is %t", tc.replaceBlanksInModelName), func(t *testing.T) {
			metrics := make(map[counters.Counter][]Metric)
			collector := &DCGMCollector{counters: c, replaceBlanksInModelName: tc.replaceBlanksInModelName}
			collector.toMetric(metrics, values, mi, 0, nil)
			assert.Len(t, metrics, 1)
			// We get metric value with 0 index
			metricValues := metrics[reflect.ValueOf(metrics).MapKeys()[0].Interface().(counters.Counter)]
			assert.Equal(t, "42", metricValues[0].Value)
			assert.Equal(t, tc.expectedGPUModelName, metricValues[0].GPUModelName)

			assert.Equal(t, mi.DeviceInfo.UUID, metricValues[0].GPUUUID)
			assert.Equal(t, mi.DeviceInfo.PCI.BusID, metricValues[0].GPUPCIBusID)
		})
	}
}

// TestDCGMCollectorUsesCreatingClient verifies a collector does not send old
// registry handles to a replacement global client after a lifecycle reset.
func TestDCGMCollectorUsesCreatingClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	creatingClient := mockdcgm.NewMockDCGM(ctrl)
	replacementClient := mockdcgm.NewMockDCGM(ctrl)
	previousClient := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(previousClient) })

	creatingClient.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP}).
		Return(nil, nil)
	collector := &DCGMCollector{client: creatingClient}
	dcgmprovider.SetClient(replacementClient)

	values, err := collector.latestValuesForBatches(dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}, [][]dcgm.Short{{dcgm.DCGM_FI_DEV_GPU_TEMP}}, 1)

	require.NoError(t, err)
	assert.Empty(t, values)
}

// TestToMetricLogsBlankValue passes a blank integer sample and checks that no metric is made and a debug
// record names the field ID, field name, entity type and entity ID.
func TestToMetricLogsBlankValue(t *testing.T) {
	buf := setupDebugLogCapture(t)

	counter := counters.Counter{
		FieldID:   150,
		FieldName: "DCGM_FI_DEV_GPU_TEMP",
		PromType:  "gauge",
	}
	mi := devicemonitoring.Info{
		Entity:     dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0},
		DeviceInfo: dcgm.Device{GPU: 0},
	}
	values := []dcgm.FieldValue_v1{
		{
			FieldID:   counter.FieldID,
			FieldType: dcgm.DCGM_FT_INT64,
			Value:     createInt64ByteArray(dcgm.DCGM_FT_INT64_BLANK),
		},
	}
	metrics := MetricsByCounter{}
	collector := &DCGMCollector{counters: []counters.Counter{counter}, hostname: "host-a"}

	collector.toMetric(metrics, values, mi, 0, nil)

	assert.Empty(t, metrics)

	got := findLogRecord(t, buf, blankValueSkippedMessage)
	assert.Equal(t, blankValueSkippedMessage, got["msg"])
	assert.Equal(t, float64(counter.FieldID), got["fieldID"])
	assert.Equal(t, counter.FieldName, got["fieldName"])
	assert.Equal(t, dcgm.FE_GPU.String(), got["entityType"])
	assert.Equal(t, float64(0), got["entityID"])
}

// TestToMetricHonorsDCGMStatusBeforeValue checks that a sample with a non-OK status is skipped and logged
// with its status even when its value looks valid, that an OK zero is emitted as "0", and that an OK value of
// an unsupported type is skipped as blank.
func TestToMetricHonorsDCGMStatusBeforeValue(t *testing.T) {
	mi := devicemonitoring.Info{
		Entity:     dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0},
		DeviceInfo: dcgm.Device{GPU: 0},
	}

	tests := []struct {
		name      string
		fieldID   dcgm.Short
		fieldType uint
		status    int
		value     [4096]byte
		wantValue string
		wantLog   string
	}{
		{
			name:      "non-OK numeric zero is skipped",
			fieldID:   dcgm.DCGM_FI_DEV_XID_ERRORS,
			fieldType: dcgm.DCGM_FT_INT64,
			status:    dcgm.DCGM_ST_NO_DATA,
			value:     createInt64ByteArray(0),
			wantLog:   nonOKStatusSkippedMessage,
		},
		{
			name:      "OK numeric zero is emitted",
			fieldID:   150,
			fieldType: dcgm.DCGM_FT_INT64,
			status:    dcgm.DCGM_ST_OK,
			value:     createInt64ByteArray(0),
			wantValue: "0",
		},
		{
			name:      "non-OK binary value is skipped before conversion",
			fieldID:   dcgm.DCGM_FI_DEV_VGPU_UTILIZATIONS,
			fieldType: dcgm.DCGM_FT_BINARY,
			status:    dcgm.DCGM_ST_NOT_SUPPORTED,
			wantLog:   nonOKStatusSkippedMessage,
		},
		{
			name:      "OK unsupported value is skipped before rendering",
			fieldID:   dcgm.DCGM_FI_DEV_VGPU_UTILIZATIONS,
			fieldType: dcgm.DCGM_FT_BINARY,
			status:    dcgm.DCGM_ST_OK,
			wantLog:   blankValueSkippedMessage,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			buf := setupDebugLogCapture(t)
			counter := counters.Counter{
				FieldID:   test.fieldID,
				FieldName: fmt.Sprintf("FIELD_%d", test.fieldID),
				PromType:  "gauge",
			}
			metrics := MetricsByCounter{}
			collector := &DCGMCollector{counters: []counters.Counter{counter}, hostname: "host-a"}

			collector.toMetric(metrics, []dcgm.FieldValue_v1{
				{
					FieldID:   test.fieldID,
					FieldType: test.fieldType,
					Status:    test.status,
					Value:     test.value,
				},
			}, mi, 0, nil)

			if test.wantValue != "" {
				require.Len(t, metrics[counter], 1)
				assert.Equal(t, test.wantValue, metrics[counter][0].Value)
				return
			}

			assert.Empty(t, metrics)
			got := findLogRecord(t, buf, test.wantLog)
			assert.Equal(t, float64(test.fieldID), got["fieldID"])
			assert.Equal(t, counter.FieldName, got["fieldName"])
			if test.wantLog == nonOKStatusSkippedMessage {
				assert.Equal(t, float64(test.status), got["status"])
			}
		})
	}
}

// TestToMetricWhenDCGM_FI_DEV_XID_ERRORSField converts XID samples of 0, a known code and an unknown code,
// and checks that each metric carries the code as err_code and the matching text, or the unknown text, as
// err_msg.
func TestToMetricWhenDCGM_FI_DEV_XID_ERRORSField(t *testing.T) {
	c := []counters.Counter{
		{
			FieldID:   dcgm.DCGM_FI_DEV_XID_ERRORS,
			FieldName: "DCGM_FI_DEV_GPU_TEMP",
			PromType:  "gauge",
			Help:      "Temperature Help info",
		},
	}

	mi := devicemonitoring.Info{
		DeviceInfo: dcgm.Device{
			UUID: "fake0",
			Identifiers: dcgm.DeviceIdentifiers{
				Model: "NVIDIA T400 4GB",
			},
			PCI: dcgm.PCIInfo{
				BusID: "00000000:0000:0000.0",
			},
		},
	}

	// testCase pairs each XID value with the expected human-readable error label.
	type testCase struct {
		name        string
		fieldValue  byte
		expectedErr string
	}

	testCases := []testCase{
		{
			name:        "when DCGM_FI_DEV_XID_ERRORS has no error",
			fieldValue:  0,
			expectedErr: xidErrCodeToText[0],
		},
		{
			name:        "when DCGM_FI_DEV_XID_ERRORS has known value",
			fieldValue:  42,
			expectedErr: xidErrCodeToText[42],
		},
		{
			name:        "when DCGM_FI_DEV_XID_ERRORS has unknown value",
			fieldValue:  255,
			expectedErr: unknownErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fieldValue := [4096]byte{}
			fieldValue[0] = tc.fieldValue
			values := []dcgm.FieldValue_v1{
				{
					FieldID:   dcgm.DCGM_FI_DEV_XID_ERRORS,
					FieldType: dcgm.DCGM_FT_INT64,
					Value:     fieldValue,
				},
			}

			metrics := make(map[counters.Counter][]Metric)
			collector := &DCGMCollector{counters: c}
			collector.toMetric(metrics, values, mi, 0, nil)
			assert.Len(t, metrics, 1)
			// We get metric value with 0 index
			metricValues := metrics[reflect.ValueOf(metrics).MapKeys()[0].Interface().(counters.Counter)]
			assert.Equal(t, fmt.Sprint(tc.fieldValue), metricValues[0].Value)
			assert.Contains(t, metricValues[0].Attributes, "err_code")
			assert.Equal(t, fmt.Sprint(tc.fieldValue), metricValues[0].Attributes["err_code"])
			assert.Contains(t, metricValues[0].Attributes, "err_msg")
			assert.Equal(t, tc.expectedErr, metricValues[0].Attributes["err_msg"])

			assert.Equal(t, mi.DeviceInfo.UUID, metricValues[0].GPUUUID)
			assert.Equal(t, mi.DeviceInfo.PCI.BusID, metricValues[0].GPUPCIBusID)
		})
	}
}

// TestDCGMCollectorGetMetricsHandlesActionableDCGMErrors checks that a failed field read returns an error and no
// metrics, and only connection, setup, and library-loading DCGM errors are marked fatal; permission, version,
// and non-DCGM errors stay ordinary scrape errors.
func TestDCGMCollectorGetMetricsHandlesActionableDCGMErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantFatal bool
	}{
		{
			name:      "connection not valid is terminal",
			err:       &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID},
			wantFatal: true,
		},
		{
			name:      "uninitialized status is terminal",
			err:       &dcgm.Error{Code: dcgm.DCGM_ST_UNINITIALIZED},
			wantFatal: true,
		},
		{
			name:      "library not found is terminal",
			err:       &dcgm.Error{Code: dcgm.DCGM_ST_LIBRARY_NOT_FOUND},
			wantFatal: true,
		},
		{
			name:      "init error is terminal",
			err:       &dcgm.Error{Code: dcgm.DCGM_ST_INIT_ERROR},
			wantFatal: true,
		},
		{
			name:      "nvml not loaded is terminal",
			err:       &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED},
			wantFatal: true,
		},
		{
			name: "no permission remains a scrape error",
			err:  &dcgm.Error{Code: dcgm.DCGM_ST_NO_PERMISSION},
		},
		{
			name: "requires root remains a scrape error",
			err:  &dcgm.Error{Code: dcgm.DCGM_ST_REQUIRES_ROOT},
		},
		{
			name: "version mismatch remains a scrape error",
			err:  &dcgm.Error{Code: dcgm.DCGM_ST_VER_MISMATCH},
		},
		{
			name: "non DCGM error remains a scrape error",
			err:  assert.AnError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			realDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)

			counter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
			deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
			deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
			deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
			deviceInfo.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
			deviceInfo.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
				DeviceInfo: dcgm.Device{GPU: 0, UUID: "GPU-0"},
			}).AnyTimes()

			watchList := *devicewatchlistmanager.NewWatchList(
				deviceInfo,
				[]dcgm.Short{counter.FieldID},
				nil,
				devicewatcher.NewDeviceWatcher(),
				1,
			)
			collector := &DCGMCollector{
				counters:        []counters.Counter{counter},
				deviceWatchList: watchList,
				hostname:        "host-a",
			}

			mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return(nil, tc.err)

			got, err := collector.GetMetrics()

			require.Error(t, err)
			assert.Equal(t, tc.wantFatal, dcgmerrors.IsFatalScrapeError(err))
			assert.Nil(t, got)
		})
	}
}

// int64FieldValue builds a successful DCGM sample with an int64 value.
func int64FieldValue(fieldID dcgm.Short, v byte) dcgm.FieldValue_v1 {
	fieldValue := [4096]byte{}
	fieldValue[0] = v
	return dcgm.FieldValue_v1{FieldID: fieldID, FieldType: dcgm.DCGM_FT_INT64, Value: fieldValue}
}

// profilingFieldValue builds a profiling sample with explicit status and timestamp metadata.
func profilingFieldValue(fieldID dcgm.Short, status int, timestamp int64, value byte) dcgm.FieldValue_v1 {
	fieldValue := int64FieldValue(fieldID, value)
	fieldValue.Status = status
	fieldValue.TS = timestamp
	return fieldValue
}

// testProfilingCounter returns the profiling counter used by collector lifecycle tests.
func testProfilingCounter() counters.Counter {
	return counters.Counter{
		FieldID:   dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE,
		FieldName: "DCGM_FI_PROF_GR_ENGINE_ACTIVE",
		PromType:  "gauge",
	}
}

// testGPUDeviceInfo returns a single-GPU provider for collector tests.
func testGPUDeviceInfo(ctrl *gomock.Controller) *mockdeviceinfo.MockProvider {
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{GPU: 0, UUID: "GPU-0"},
	}).AnyTimes()
	return deviceInfo
}

// newTestProfilingCollector creates a watched profiling collector with optional additional fields.
func newTestProfilingCollector(
	t *testing.T,
	deviceInfo deviceinfo.Provider,
	watcher devicewatcher.WatchInstaller,
	interval time.Duration,
	additionalCounters ...counters.Counter,
) *DCGMCollector {
	t.Helper()
	counter := testProfilingCounter()
	selectedCounters := append([]counters.Counter{counter}, additionalCounters...)
	fields := make([]dcgm.Short, len(selectedCounters))
	for i, selected := range selectedCounters {
		fields[i] = selected.FieldID
	}
	watchList := *devicewatchlistmanager.NewWatchListWithGroups(
		deviceInfo,
		fields,
		nil,
		[]devicewatcher.FieldWatchGroup{{
			Name:         "profiling",
			Fields:       fields,
			IntervalMSec: interval.Milliseconds(),
		}},
		watcher,
		interval.Milliseconds(),
	)
	collector, err := NewDCGMCollector(selectedCounters, "host-a", &appconfig.Config{}, watchList)
	require.NoError(t, err)
	return collector
}

// TestResolveProfilingStaleWindows verifies field filtering and interval validation.
func TestResolveProfilingStaleWindows(t *testing.T) {
	profilingCounter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_PROF_TEST"}
	nonProfilingCounter := counters.Counter{FieldID: 151, FieldName: "DCGM_FI_DEV_GPU_TEMP"}
	tests := []struct {
		name            string
		counterList     []counters.Counter
		watchedFields   []dcgm.Short
		fieldWatchGroup []devicewatcher.FieldWatchGroup
		want            map[dcgm.Short]time.Duration
		wantErr         string
	}{
		{
			name:            "profiling field uses twice its interval",
			counterList:     []counters.Counter{profilingCounter, nonProfilingCounter},
			watchedFields:   []dcgm.Short{150, 151},
			fieldWatchGroup: []devicewatcher.FieldWatchGroup{{Fields: []dcgm.Short{150, 151}, IntervalMSec: 75}},
			want:            map[dcgm.Short]time.Duration{150: 150 * time.Millisecond},
		},
		{
			name:        "shared field does not mark slower scope stale",
			counterList: []counters.Counter{profilingCounter}, watchedFields: []dcgm.Short{150},
			fieldWatchGroup: []devicewatcher.FieldWatchGroup{{Fields: []dcgm.Short{150}, IntervalMSec: 30000}, {Fields: []dcgm.Short{150}, IntervalMSec: 5000}},
			want:            map[dcgm.Short]time.Duration{150: time.Minute},
		},
		{
			name:            "non-profiling field ignores invalid interval",
			counterList:     []counters.Counter{nonProfilingCounter},
			watchedFields:   []dcgm.Short{151},
			fieldWatchGroup: []devicewatcher.FieldWatchGroup{{Fields: []dcgm.Short{151}, IntervalMSec: 0}},
		},
		{
			name:            "unwatched profiling field is ignored",
			counterList:     []counters.Counter{profilingCounter, nonProfilingCounter},
			watchedFields:   []dcgm.Short{151},
			fieldWatchGroup: []devicewatcher.FieldWatchGroup{{Fields: []dcgm.Short{151}, IntervalMSec: 75}},
		},
		{
			name:            "profiling field rejects invalid interval",
			counterList:     []counters.Counter{profilingCounter},
			watchedFields:   []dcgm.Short{150},
			fieldWatchGroup: []devicewatcher.FieldWatchGroup{{Fields: []dcgm.Short{150}, IntervalMSec: 0}},
			wantErr:         "invalid watch interval",
		},
		{
			name:          "profiling field requires configured interval",
			counterList:   []counters.Counter{profilingCounter},
			watchedFields: []dcgm.Short{150},
			wantErr:       "no configured watch interval",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			windows, err := resolveProfilingStaleWindows(
				test.counterList,
				test.watchedFields,
				test.fieldWatchGroup,
			)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.want, windows)
		})
	}
}

// TestObserveProfilingSamplesUsesTimestampNotValue proves zero values remain valid when timestamps advance.
func TestObserveProfilingSamplesUsesTimestampNotValue(t *testing.T) {
	fieldID := dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE
	entity := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	now := time.Unix(100, 0)
	collector := &DCGMCollector{
		profilingStaleWindows: map[dcgm.Short]time.Duration{fieldID: 100 * time.Millisecond},
		profilingSamples:      make(map[profilingSampleKey]profilingSample),
		now:                   func() time.Time { return now },
	}

	assert.Nil(t, collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldID, dcgm.DCGM_ST_OK, 1, 0),
	}))
	now = now.Add(100 * time.Millisecond)
	assert.Nil(t, collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldID, dcgm.DCGM_ST_OK, 2, 0),
	}))
}

// TestObserveProfilingSamplesDetectsFrozenTimestampAtThreshold verifies the exact stale boundary.
func TestObserveProfilingSamplesDetectsFrozenTimestampAtThreshold(t *testing.T) {
	fieldID := dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE
	entity := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	now := time.Unix(100, 0)
	collector := &DCGMCollector{
		profilingStaleWindows: map[dcgm.Short]time.Duration{fieldID: 100 * time.Millisecond},
		profilingSamples:      make(map[profilingSampleKey]profilingSample),
		now:                   func() time.Time { return now },
	}
	value := profilingFieldValue(fieldID, dcgm.DCGM_ST_OK, 10, 99)

	assert.Nil(t, collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{value}))
	now = now.Add(99 * time.Millisecond)
	assert.Nil(t, collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{value}))
	now = now.Add(time.Millisecond)
	reason := collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{value})
	require.NotNil(t, reason)
	assert.Equal(t, 100*time.Millisecond, reason.staleFor)
}

// TestObserveProfilingSamplesTracksEntitiesAndFieldsIndependently verifies freshness key isolation.
func TestObserveProfilingSamplesTracksEntitiesAndFieldsIndependently(t *testing.T) {
	fieldA := dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE
	fieldB := dcgm.DCGM_FI_PROF_SM_ACTIVE
	entityA := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	entityB := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 1}
	now := time.Unix(100, 0)
	collector := &DCGMCollector{
		profilingStaleWindows: map[dcgm.Short]time.Duration{
			fieldA: 100 * time.Millisecond,
			fieldB: 100 * time.Millisecond,
		},
		profilingSamples: make(map[profilingSampleKey]profilingSample),
		now:              func() time.Time { return now },
	}

	assert.Nil(t, collector.observeProfilingSamples(entityA, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldA, dcgm.DCGM_ST_OK, 1, 0),
		profilingFieldValue(fieldB, dcgm.DCGM_ST_OK, 1, 0),
	}))
	assert.Nil(t, collector.observeProfilingSamples(entityB, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldA, dcgm.DCGM_ST_OK, 1, 0),
	}))

	now = now.Add(100 * time.Millisecond)
	assert.Nil(t, collector.observeProfilingSamples(entityA, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldB, dcgm.DCGM_ST_OK, 2, 0),
	}))
	assert.Nil(t, collector.observeProfilingSamples(entityB, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldA, dcgm.DCGM_ST_OK, 2, 0),
	}))
	reason := collector.observeProfilingSamples(entityA, []dcgm.FieldValue_v1{
		profilingFieldValue(fieldA, dcgm.DCGM_ST_OK, 1, 0),
	})
	require.NotNil(t, reason)
	assert.Equal(t, entityA.EntityId, reason.key.entityID)
	assert.Equal(t, fieldA, reason.key.fieldID)
}

// TestObserveProfilingSamplesRepairsOnlyWatchLifecycleStatuses verifies field-status policy.
func TestObserveProfilingSamplesRepairsOnlyWatchLifecycleStatuses(t *testing.T) {
	fieldID := dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE
	entity := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	tests := []struct {
		name       string
		status     int
		wantRepair bool
	}{
		{name: "not watched", status: dcgm.DCGM_ST_NOT_WATCHED, wantRepair: true},
		{name: "stale data", status: dcgm.DCGM_ST_STALE_DATA, wantRepair: true},
		{name: "not configured", status: dcgm.DCGM_ST_NOT_CONFIGURED},
		{name: "profiling library error", status: dcgm.DCGM_ST_PROFILING_LIBRARY_ERROR},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := &DCGMCollector{
				profilingStaleWindows: map[dcgm.Short]time.Duration{fieldID: 100 * time.Millisecond},
				profilingSamples:      make(map[profilingSampleKey]profilingSample),
			}
			reason := collector.observeProfilingSamples(entity, []dcgm.FieldValue_v1{
				profilingFieldValue(fieldID, tt.status, 1, 0),
			})
			assert.Equal(t, tt.wantRepair, reason != nil)
		})
	}
}

// TestDCGMCollectorRepairsOnlyWatchLifecycleAPIErrors verifies API-error classification.
func TestDCGMCollectorRepairsOnlyWatchLifecycleAPIErrors(t *testing.T) {
	fieldID := dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE
	tests := []struct {
		name       string
		err        error
		profiling  bool
		wantRepair bool
	}{
		{name: "not watched", err: &dcgm.Error{Code: dcgm.DCGM_ST_NOT_WATCHED}, profiling: true, wantRepair: true},
		{name: "stale data", err: &dcgm.Error{Code: dcgm.DCGM_ST_STALE_DATA}, profiling: true, wantRepair: true},
		{name: "not configured", err: &dcgm.Error{Code: dcgm.DCGM_ST_NOT_CONFIGURED}, profiling: true},
		{name: "profiling library error", err: &dcgm.Error{Code: dcgm.DCGM_ST_PROFILING_LIBRARY_ERROR}, profiling: true},
		{name: "fatal error", err: &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}, profiling: true},
		{name: "non DCGM error", err: assert.AnError, profiling: true},
		{name: "no profiling fields", err: &dcgm.Error{Code: dcgm.DCGM_ST_NOT_WATCHED}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collector := &DCGMCollector{}
			if tt.profiling {
				collector.profilingStaleWindows = map[dcgm.Short]time.Duration{fieldID: 2 * time.Second}
			}
			reason := collector.repairReasonForError(tt.err)
			assert.Equal(t, tt.wantRepair, reason != nil)
		})
	}
}

// stringFieldValue builds a successful DCGM sample with a string value.
func stringFieldValue(fieldID dcgm.Short, v string) dcgm.FieldValue_v1 {
	fieldValue := [4096]byte{}
	copy(fieldValue[:], v)
	return dcgm.FieldValue_v1{FieldID: fieldID, FieldType: dcgm.DCGM_FT_STRING, Value: fieldValue}
}

// TestDCGMCollectorCleanupRunsAllCleanups checks that Cleanup runs each watch cleanup once, even when Cleanup is
// called twice.
func TestDCGMCollectorCleanupRunsAllCleanups(t *testing.T) {
	var calls int
	c := &DCGMCollector{
		watchResult: watchResultFromCleanups([]func(){
			func() { calls++ },
			func() { calls++ },
		}),
	}

	c.Cleanup()
	c.Cleanup()

	assert.Equal(t, 2, calls)
}

// TestDCGMCollectorRearmInstallsReplacementBeforeRetirement verifies watch operation ordering.
func TestDCGMCollectorRearmInstallsReplacementBeforeRetirement(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)

	// Record teardown, replacement, refresh, and final cleanup in execution order.
	var steps []string
	initialWatch := watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() { steps = append(steps, "old cleanup") }}, nil)
	replacementWatch := watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) (
			[]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error,
		) {
			steps = append(steps, "replacement watch")
			return nil, nil, []func(){func() { steps = append(steps, "new cleanup") }}, nil
		})
	update := mockDCGM.EXPECT().UpdateAllFields().DoAndReturn(func() error {
		steps = append(steps, "field update")
		return nil
	})
	gomock.InOrder(initialWatch, replacementWatch, update)

	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	require.NoError(t, collector.rearmProfilingWatch())
	collector.Cleanup()
	collector.Cleanup()

	assert.Equal(t, []string{"replacement watch", "old cleanup", "field update", "new cleanup"}, steps)
}

// TestDCGMCollectorRepairRetriesKeepHealthySamples drives two failed
// replacement attempts and verifies that the old watch keeps sampling.
func TestDCGMCollectorRepairRetriesKeepHealthySamples(t *testing.T) {
	ctrl := gomock.NewController(t)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	native := mockdcgm.NewMockDCGM(ctrl)
	previous := dcgmprovider.Client()
	dcgmprovider.SetClient(native)
	t.Cleanup(func() { dcgmprovider.SetClient(previous) })

	var oldCleanupCalls, candidateCleanupCalls, attempts int
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() { oldCleanupCalls++ }}, nil)
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) (
			[]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error,
		) {
			attempts++
			return nil, nil, []func(){func() { candidateCleanupCalls++ }}, assert.AnError
		}).Times(2)

	stale := testProfilingCounter()
	healthy := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_DRAM_ACTIVE, FieldName: "DCGM_FI_PROF_DRAM_ACTIVE", PromType: "gauge"}
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second, healthy)
	t.Cleanup(collector.Cleanup)

	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	native.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{stale.FieldID, healthy.FieldID}).
		DoAndReturn(func(dcgm.Field_Entity_Group, uint, []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
			if oldCleanupCalls > 0 {
				return nil, nil
			}

			return []dcgm.FieldValue_v1{
				profilingFieldValue(stale.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
				profilingFieldValue(healthy.FieldID, dcgm.DCGM_ST_OK, now.UnixMicro(), 5),
			}, nil
		}).Times(3)

	for _, wantAttempts := range []int{1, 1, 2} {
		metrics, err := collector.GetMetrics()
		require.NoError(t, err)
		require.Len(t, metrics[healthy], 1)
		assert.Equal(t, now.UnixMicro(), metrics[healthy][0].Timestamp)
		assert.Equal(t, wantAttempts, attempts)
		assert.Equal(t, wantAttempts, candidateCleanupCalls)
		assert.Zero(t, oldCleanupCalls)
		now = now.Add(time.Second)
	}

	collector.Cleanup()
	assert.Equal(t, 1, oldCleanupCalls)
}

// TestDCGMCollectorRearmRetainsReplacementCleanupWhenUpdateFails verifies post-watch failure cleanup.
func TestDCGMCollectorRearmRetainsReplacementCleanupWhenUpdateFails(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	var oldCleanupCalls, newCleanupCalls int

	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() { oldCleanupCalls++ }}, nil)
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() { newCleanupCalls++ }}, nil)
	mockDCGM.EXPECT().UpdateAllFields().Return(assert.AnError)

	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	err := collector.rearmProfilingWatch()
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 1, oldCleanupCalls)
	assert.Zero(t, newCleanupCalls, "a refresh failure keeps the installed replacement")

	collector.Cleanup()

	assert.Equal(t, 1, oldCleanupCalls)
	assert.Equal(t, 1, newCleanupCalls)
}

// TestDCGMCollectorRepairsFrozenProfilingTimestampAndRetries verifies the silent-failure recovery path.
func TestDCGMCollectorRepairsFrozenProfilingTimestampAndRetries(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := testProfilingCounter()
	temperatureCounter := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	fields := []dcgm.Short{counter.FieldID, temperatureCounter.FieldID}
	var cleanupCalls int

	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() { cleanupCalls++ }}, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second, temperatureCounter)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }

	// Establish an initial zero-valued sample as the freshness baseline.
	staleValue := profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 0)
	staleValues := []dcgm.FieldValue_v1{staleValue, int64FieldValue(temperatureCounter.FieldID, 42)}
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).
		Return(staleValues, nil)
	_, err := collector.GetMetrics()
	require.NoError(t, err)

	// At the stale threshold, rewatch and return only the retry's fresh sample.
	now = now.Add(2 * time.Second)
	staleRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).
		Return(staleValues, nil)
	rewatch := watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) (
			[]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error,
		) {
			assert.Zero(t, cleanupCalls)
			now = now.Add(time.Second)
			return nil, nil, []func(){func() { cleanupCalls++ }}, nil
		})
	update := mockDCGM.EXPECT().UpdateAllFields().Return(nil)
	freshRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).
		Return([]dcgm.FieldValue_v1{
			profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 0),
			int64FieldValue(temperatureCounter.FieldID, 43),
		}, nil)
	gomock.InOrder(staleRead, rewatch, update, freshRead)

	got, err := collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	assert.Equal(t, "0", got[counter][0].Value)
	assert.Equal(t, int64(11), got[counter][0].Timestamp)
	require.Len(t, got[temperatureCounter], 1)
	assert.Equal(t, "43", got[temperatureCounter][0].Value)
	assert.Equal(t, int64(103_000_000), got[temperatureCounter][0].Timestamp)
	collector.Cleanup()
	assert.Equal(t, 2, cleanupCalls)
}

// TestDCGMCollectorRejectsSameTimestampAfterRepair checks that when a profiling value stays on the same
// timestamp past the stale limit, the collector rewatches, refreshes, and retries once, and drops the value if
// the retry still returns that timestamp.
func TestDCGMCollectorRejectsSameTimestampAfterRepair(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := testProfilingCounter()

	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	staleValue := []dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 0),
	}

	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(staleValue, nil)
	_, err := collector.GetMetrics()
	require.NoError(t, err)

	now = now.Add(2 * time.Second)
	firstStaleRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(staleValue, nil)
	rewatch := watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	update := mockDCGM.EXPECT().UpdateAllFields().Return(nil)
	retrySameTimestamp := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(staleValue, nil)
	gomock.InOrder(firstStaleRead, rewatch, update, retrySameTimestamp)

	got, err := collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got)
	collector.Cleanup()
}

// TestDCGMCollectorPreservesHealthyMetricsWhenRepairFails checks that when the rewatch for a not-watched
// profiling field fails, the profiling series is dropped but the temperature series from the same read is kept
// with the scrape time taken before the repair.
func TestDCGMCollectorPreservesHealthyMetricsWhenRepairFails(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	profilingCounter := testProfilingCounter()
	temperatureCounter := counters.Counter{
		FieldID:   dcgm.DCGM_FI_DEV_GPU_TEMP,
		FieldName: "DCGM_FI_DEV_GPU_TEMP",
		PromType:  "gauge",
	}
	fields := []dcgm.Short{profilingCounter.FieldID, temperatureCounter.FieldID}
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second, temperatureCounter)
	now := time.Unix(100, 123_456_789)
	collector.now = func() time.Time { return now }

	mockDCGM.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
		profilingFieldValue(profilingCounter.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
		int64FieldValue(temperatureCounter.FieldID, 42),
	}, nil)
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) (
			[]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error,
		) {
			now = now.Add(time.Second)
			return nil, nil, nil, assert.AnError
		})

	got, err := collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got[profilingCounter])
	require.Len(t, got[temperatureCounter], 1)
	assert.Equal(t, "42", got[temperatureCounter][0].Value)
	assert.Equal(t, int64(100_123_456), got[temperatureCounter][0].Timestamp)
	collector.Cleanup()
}

// TestOTLPProfilingIsolation confines repair to Prometheus failures and preserves shared watches.
func TestOTLPProfilingIsolation(t *testing.T) {
	for _, tt := range []struct {
		name           string
		otlpStatus     int
		selectedStatus int
		frozen         bool
		watches        int
		wantProfile    string
	}{
		{name: "not watched", otlpStatus: dcgm.DCGM_ST_NOT_WATCHED, watches: 1, wantProfile: "5"},
		{name: "stale status", otlpStatus: dcgm.DCGM_ST_STALE_DATA, watches: 1, wantProfile: "5"},
		{name: "frozen timestamp", frozen: true, watches: 1, wantProfile: "5"},
		{name: "Prometheus failure repairs shared watches", selectedStatus: dcgm.DCGM_ST_NOT_WATCHED, watches: 2, wantProfile: "6"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			previous := dcgmprovider.Client()
			// Each installed watch result is closed once: at repair or at cleanup.
			dcgmprovider.SetClient(native)
			t.Cleanup(func() { dcgmprovider.SetClient(previous) })

			native.EXPECT().GetAllDeviceCount().Return(uint(1), nil)
			native.EXPECT().GetDeviceInfo(uint(0)).Return(dcgm.Device{GPU: 0, UUID: "GPU-0"}, nil)
			native.EXPECT().GetGPUStatus(gomock.Any()).Return(dcgm.EntityStatusUnknown).AnyTimes()
			native.EXPECT().GetNvLinkLinkStatus().Return(nil, nil)
			native.EXPECT().GetGPUInstanceHierarchy().Return(dcgm.MigHierarchy_v2{}, nil)
			native.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
				return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_GPU}, nil
			}).AnyTimes()

			profile := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
			temperature := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
			selected := counters.CounterList{profile, temperature}
			sources, err := signalcatalog.WatchSourcesFor("gpu.memory_interface.utilization", signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			config := &appconfig.Config{
				EnableOTLP: true, GPUDeviceOptions: appconfig.DeviceOptions{Flex: true},
				OTLPWatchCollections: []appconfig.OTLPWatchCollection{{Name: "telemetry", Sources: sources, Interval: 1000}},
			}
			manager := devicewatchlistmanager.NewWatchListManager(selected, config)
			require.NoError(t, manager.CreateEntityWatchList(dcgm.FE_GPU, devicewatcher.NewDeviceWatcherWithClient(native), 1000))
			list, exists := manager.EntityWatchList(dcgm.FE_GPU)
			require.True(t, exists)
			require.True(t, list.HasOTLPWatches())
			reads, err := list.Reads()
			require.NoError(t, err)
			require.Len(t, reads, 1)
			require.ElementsMatch(t, []dcgm.Short{
				profile.FieldID, temperature.FieldID, dcgm.DCGM_FI_PROF_DRAM_ACTIVE,
				dcgm.DCGM_FI_DEV_PCIE_MAX_LINK_GEN, dcgm.DCGM_FI_DEV_PCIE_MAX_LINK_WIDTH,
				dcgm.DCGM_FI_DEV_PCIE_LINK_GEN, dcgm.DCGM_FI_DEV_PCIE_LINK_WIDTH,
			}, reads[0].Fields)

			var installs, cleanups []any
			for i := range tt.watches {
				group, fieldGroup := dcgm.GroupHandle{}, dcgm.FieldHandle{}
				group.SetHandle(uintptr(2*i + 1))
				fieldGroup.SetHandle(uintptr(2*i + 2))
				installs = append(installs,
					native.EXPECT().CreateGroup(gomock.Any()).Return(group, nil),
					native.EXPECT().AddEntityToGroup(group, dcgm.FE_GPU, uint(0)).Return(nil),
					native.EXPECT().FieldGroupCreate(gomock.Any(), reads[0].Fields).Return(fieldGroup, nil),
					native.EXPECT().WatchFieldsWithGroupExNoRefresh(fieldGroup, group, int64(1_000_000), 600.0, int32(0)).Return(nil),
				)
				cleanups = append(cleanups,
					native.EXPECT().UnwatchFields(fieldGroup, group).Return(nil),
					native.EXPECT().FieldGroupDestroy(fieldGroup).Return(nil),
					native.EXPECT().DestroyGroup(group).Return(nil),
				)
			}
			gomock.InOrder(append(installs, cleanups...)...)

			collector, err := NewDCGMCollector(selected, "", config, list)
			require.NoError(t, err)
			defer collector.Cleanup()

			now := time.Unix(100, 0)
			collector.now = func() time.Time { return now }
			values := []dcgm.FieldValue_v1{
				profilingFieldValue(dcgm.DCGM_FI_PROF_DRAM_ACTIVE, tt.otlpStatus, 10, 1),
				profilingFieldValue(profile.FieldID, tt.selectedStatus, 10, 5),
				int64FieldValue(temperature.FieldID, 42),
			}

			if tt.frozen {
				native.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), reads[0].Fields).Return(values, nil)
				_, err := collector.GetMetrics()
				require.NoError(t, err)
				now = now.Add(2 * time.Second)
				values[1].TS = 11
			}

			firstRead := native.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), reads[0].Fields).Return(values, nil)
			if tt.watches == 2 {
				fresh := slices.Clone(values)
				fresh[1] = profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 11, 6)
				refresh := native.EXPECT().UpdateAllFields().Return(nil)
				retry := native.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), reads[0].Fields).Return(fresh, nil)
				gomock.InOrder(firstRead, refresh, retry)
			}

			got, err := collector.GetMetrics()
			require.NoError(t, err)
			require.Len(t, got, 2)
			require.Len(t, got[profile], 1)
			require.Equal(t, tt.wantProfile, got[profile][0].Value)
			require.Equal(t, "42", got[temperature][0].Value)
			require.NotContains(t, collector.profilingStaleWindows, dcgm.Short(dcgm.DCGM_FI_PROF_DRAM_ACTIVE))
		})
	}
}

// TestDCGMCollectorRepairsProfilingLifecycleStatuses verifies immediate status-triggered repair.
func TestDCGMCollectorRepairsProfilingLifecycleStatuses(t *testing.T) {
	for _, status := range []int{dcgm.DCGM_ST_NOT_WATCHED, dcgm.DCGM_ST_STALE_DATA} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			realDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)
			deviceInfo := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			counter := testProfilingCounter()

			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
			collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
			collector.now = func() time.Time { return time.Unix(100, 0) }

			// A lifecycle status triggers teardown, rewatch, refresh, and one retry.
			firstRead := mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return([]dcgm.FieldValue_v1{profilingFieldValue(counter.FieldID, status, 10, 0)}, nil)
			rewatch := watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
			update := mockDCGM.EXPECT().UpdateAllFields().Return(nil)
			retry := mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return([]dcgm.FieldValue_v1{profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 5)}, nil)
			gomock.InOrder(firstRead, rewatch, update, retry)

			got, err := collector.GetMetrics()
			require.NoError(t, err)
			require.Len(t, got[counter], 1)
			assert.Equal(t, "5", got[counter][0].Value)
			collector.Cleanup()
		})
	}
}

// TestDCGMCollectorRepairReplaysAndRefreshes checks profiling repair through
// the watch client, including a failed restore and a full field-group table.
func TestDCGMCollectorRepairReplaysAndRefreshes(t *testing.T) {
	for _, tt := range []struct {
		name       string
		watches    int
		restoreErr error
		capacity   int
	}{
		{name: "one watch", watches: 1},
		{name: "eight watches", watches: 8},
		{name: "sixteen watches", watches: 16},
		{name: "insufficient field-group slots for a replacement", watches: 33, capacity: 64},
		{name: "restore loses connection", watches: 1, restoreErr: &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			previousDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(previousDCGM) })

			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			client := dcgmprovider.NewWatchClient(native)
			dcgmprovider.SetClient(client)
			deviceInfo := testGPUDeviceInfo(ctrl)
			counter := testProfilingCounter()

			// Each extra 127 fields adds one field group on the same GPU.
			var extra []counters.Counter
			for i := range 127 * (tt.watches - 1) {
				fieldID := dcgm.Short(2000 + i)
				extra = append(extra, counters.Counter{FieldID: fieldID, FieldName: fmt.Sprintf("FIELD_%d", fieldID), PromType: "gauge"})
			}

			var healthy counters.Counter
			if tt.capacity > 0 {
				// The last field belongs to a separate, healthy core watch.
				healthy = extra[len(extra)-1]
			}
			calls := mockProfilingRepair(t, native, counter.FieldID, healthy.FieldID, tt.watches, tt.capacity, tt.restoreErr)

			collector := newTestProfilingCollector(t, deviceInfo, devicewatcher.NewDeviceWatcherWithClient(client), time.Second, extra...)
			t.Cleanup(collector.Cleanup)
			previous := collector.watchResult
			var rechecks int
			collector.SetTopologyRecheck(func() { rechecks++ })
			require.Equal(t, tt.watches, calls.watchCalls)
			require.Zero(t, calls.refreshes)

			got, err := collector.GetMetrics()

			assert.Equal(t, 1, calls.profilingUnwatches)
			if tt.capacity > 0 {
				require.Same(t, previous, collector.watchResult, "the collector still owns the existing handles")
				assert.Equal(t, 1, calls.fieldGroupRefusals)
				assert.Zero(t, calls.healthyUnwatches, "repair leaves the healthy core watch installed")
				assert.Equal(t, 2*tt.watches, calls.watchCalls, "install each watch at startup and once in replay")
				require.Len(t, got[healthy], 1)
				assert.EqualValues(t, 11, got[healthy][0].Timestamp)
			} else {
				require.NotSame(t, previous, collector.watchResult, "cleanup owns the installed replacement")
				assert.Equal(t, 3*tt.watches, calls.watchCalls, "install each watch at startup, at repair, and once in replay")
			}
			if tt.restoreErr != nil {
				require.ErrorIs(t, err, tt.restoreErr)
				assert.Zero(t, calls.refreshes)
				assert.Equal(t, 1, rechecks)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, 1, calls.refreshes)
			require.Len(t, got[counter], 1)
			assert.EqualValues(t, 11, got[counter][0].Timestamp)
		})
	}
}

// profilingRepairGroup identifies which streams a group watches.
type profilingRepairGroup struct {
	profiling bool
	healthy   bool
}

// profilingRepairEngine models connection-owned watches and a bounded field-group table.
type profilingRepairEngine struct {
	groups             map[dcgm.FieldHandle]profilingRepairGroup
	nextFieldGroup     uintptr
	profilingField     dcgm.Short
	healthyField       dcgm.Short
	capacity           int
	restoreErr         error
	profilingActive    bool
	healthyActive      bool
	watchCalls         int
	refreshes          int
	profilingUnwatches int
	healthyUnwatches   int
	fieldGroupRefusals int
}

// mockProfilingRepair wires the fake engine into DCGM's native group and watch calls.
func mockProfilingRepair(
	t *testing.T, native *mockdcgm.MockDCGM, profilingField, healthyField dcgm.Short, watches, capacity int, restoreErr error,
) *profilingRepairEngine {
	t.Helper()

	engine := &profilingRepairEngine{
		groups:         make(map[dcgm.FieldHandle]profilingRepairGroup),
		profilingField: profilingField,
		healthyField:   healthyField,
		capacity:       capacity,
		restoreErr:     restoreErr,
	}
	createCalls, destroyCalls := 2*watches, 2*watches
	if capacity > 0 {
		// Startup and the partial replacement fill the table. The next
		// create is refused. Rollback and final cleanup free every slot.
		createCalls, destroyCalls = capacity+1, capacity
	}

	var nextGroup uintptr
	native.EXPECT().CreateGroup(gomock.Any()).DoAndReturn(func(string) (dcgm.GroupHandle, error) {
		nextGroup++
		var group dcgm.GroupHandle
		group.SetHandle(nextGroup)
		return group, nil
	}).Times(2)
	native.EXPECT().AddEntityToGroup(gomock.Any(), dcgm.FE_GPU, uint(0)).Return(nil).Times(2)
	native.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(engine.createFieldGroup).Times(createCalls)
	native.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(engine.watchFields).AnyTimes()
	native.EXPECT().UnwatchFields(gomock.Any(), gomock.Any()).DoAndReturn(engine.unwatchFields).AnyTimes()
	native.EXPECT().FieldGroupDestroy(gomock.Any()).DoAndReturn(func(fields dcgm.FieldHandle) error {
		delete(engine.groups, fields)
		return nil
	}).Times(destroyCalls)
	native.EXPECT().DestroyGroup(gomock.Any()).Return(nil).Times(2)
	native.EXPECT().UpdateAllFields().DoAndReturn(func() error {
		engine.refreshes++
		assert.True(t, engine.profilingActive, "restore the profiling watch before refresh")
		return nil
	}).AnyTimes()
	native.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), gomock.Any()).DoAndReturn(engine.readFields).AnyTimes()

	return engine
}

// createFieldGroup tracks live handles and returns DCGM's error at capacity.
func (e *profilingRepairEngine) createFieldGroup(_ string, fields []dcgm.Short) (dcgm.FieldHandle, error) {
	if e.capacity > 0 && len(e.groups) >= e.capacity {
		e.fieldGroupRefusals++
		return dcgm.FieldHandle{}, errors.New("max limit reached for the object")
	}

	e.nextFieldGroup++
	var group dcgm.FieldHandle
	group.SetHandle(e.nextFieldGroup)
	e.groups[group] = profilingRepairGroup{
		profiling: slices.Contains(fields, e.profilingField),
		healthy:   e.healthyField != 0 && slices.Contains(fields, e.healthyField),
	}

	return group, nil
}

// watchFields installs the streams covered by the group and can fail during restore.
func (e *profilingRepairEngine) watchFields(fields dcgm.FieldHandle, _ dcgm.GroupHandle, _ int64, _ float64, _ int32) error {
	e.watchCalls++
	group := e.groups[fields]
	if group.healthy {
		e.healthyActive = true
	}
	if group.profiling {
		if e.profilingUnwatches > 0 && e.restoreErr != nil {
			return e.restoreErr
		}

		e.profilingActive = true
	}

	return nil
}

// unwatchFields clears native streams even when another group also watches them.
func (e *profilingRepairEngine) unwatchFields(fields dcgm.FieldHandle, _ dcgm.GroupHandle) error {
	group := e.groups[fields]
	if group.healthy {
		e.healthyActive = false
		e.healthyUnwatches++
	}
	if group.profiling {
		e.profilingActive = false
		e.profilingUnwatches++
	}

	return nil
}

// readFields returns fresh profiling only after a successful watch and refresh.
func (e *profilingRepairEngine) readFields(_ dcgm.Field_Entity_Group, _ uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
	var samples []dcgm.FieldValue_v1
	if slices.Contains(fields, e.profilingField) {
		sample := profilingFieldValue(e.profilingField, dcgm.DCGM_ST_NOT_WATCHED, 10, 0)
		if e.profilingActive && e.refreshes > 0 {
			sample = profilingFieldValue(e.profilingField, dcgm.DCGM_ST_OK, 11, 5)
		}

		samples = append(samples, sample)
	}
	if e.healthyActive && slices.Contains(fields, e.healthyField) {
		samples = append(samples, profilingFieldValue(e.healthyField, dcgm.DCGM_ST_OK, int64(10+e.refreshes), 5))
	}

	return samples, nil
}

// TestDCGMCollectorDoesNotRepairNonLifecycleProfilingStatuses verifies excluded status.
func TestDCGMCollectorDoesNotRepairNonLifecycleProfilingStatuses(t *testing.T) {
	for _, status := range []int{dcgm.DCGM_ST_NOT_CONFIGURED, dcgm.DCGM_ST_PROFILING_LIBRARY_ERROR} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			realDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)
			deviceInfo := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			counter := testProfilingCounter()

			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
			collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
			mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return([]dcgm.FieldValue_v1{profilingFieldValue(counter.FieldID, status, 10, 5)}, nil)

			_, err := collector.GetMetrics()
			require.NoError(t, err)
			collector.Cleanup()
		})
	}
}

// TestDCGMCollectorDoesNotRefreshNonProfilingFields verifies the unchanged non-profiling path.
func TestDCGMCollectorDoesNotRefreshNonProfilingFields(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	watchList := *devicewatchlistmanager.NewWatchList(deviceInfo, []dcgm.Short{counter.FieldID}, nil, watcher, 1000)

	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector, err := NewDCGMCollector([]counters.Counter{counter}, "host-a", &appconfig.Config{}, watchList)
	require.NoError(t, err)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return([]dcgm.FieldValue_v1{int64FieldValue(counter.FieldID, 42)}, nil)

	got, err := collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	collector.Cleanup()
}

// TestDCGMCollectorFallsBackAfterRetryFailure verifies the single-retry limit preserves scrape health.
func TestDCGMCollectorFallsBackAfterRetryFailure(t *testing.T) {
	tests := []struct {
		name      string
		retryVals []dcgm.FieldValue_v1
		retryErr  error
		wantFatal bool
	}{
		{name: "API failure", retryErr: assert.AnError},
		{
			name:      "fatal API failure",
			retryErr:  &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID},
			wantFatal: true,
		},
		{
			name: "repeated stale status",
			retryVals: []dcgm.FieldValue_v1{
				profilingFieldValue(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			realDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)
			deviceInfo := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			counter := testProfilingCounter()

			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
			collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
			rechecks := 0
			collector.SetTopologyRecheck(func() { rechecks++ })

			// Only one replacement watch is expected, even when the retry is still bad.
			mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return([]dcgm.FieldValue_v1{
					profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
				}, nil)
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
			mockDCGM.EXPECT().UpdateAllFields().Return(nil)
			mockDCGM.EXPECT().
				EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
				Return(tt.retryVals, tt.retryErr)

			got, err := collector.GetMetrics()
			if tt.retryErr != nil {
				assert.Equal(t, 1, rechecks, "API failures request discovery immediately")
			} else {
				assert.Zero(t, rechecks, "pending samples get a full watch window before discovery")
			}
			if tt.wantFatal {
				require.Error(t, err)
				assert.True(t, dcgmerrors.IsFatalScrapeError(err))
				assert.Nil(t, got)
				collector.Cleanup()
				return
			}
			require.NoError(t, err)
			assert.Empty(t, got)
			collector.Cleanup()
		})
	}
}

// TestDCGMCollectorReturnsFatalErrorWhenProfilingRearmFails verifies stale
// watch recovery never converts a broken DCGM session into a successful scrape.
func TestDCGMCollectorReturnsFatalErrorWhenProfilingRearmFails(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := testProfilingCounter()

	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return([]dcgm.FieldValue_v1{
			profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
		}, nil)
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, nil, &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID})

	got, err := collector.GetMetrics()

	require.Error(t, err)
	assert.True(t, dcgmerrors.IsFatalScrapeError(err))
	assert.Nil(t, got)
	collector.Cleanup()
}

// TestDCGMCollectorRateLimitsFailedRepair verifies backoff after a failed rewatch.
func TestDCGMCollectorRateLimitsFailedRepair(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := testProfilingCounter()

	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	rechecks := 0
	collector.SetTopologyRecheck(func() { rechecks++ })
	repairableValue := []dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
	}

	// The first repair attempt tears down the old watch and fails during replacement.
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(repairableValue, nil)
	watcher.EXPECT().
		WatchDeviceFieldGroups(gomock.Any(), deviceInfo).
		Return(nil, nil, []func(){func() {}}, assert.AnError)

	got, err := collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got)

	assert.Equal(t, 1, rechecks)

	// The same stale status cannot trigger another watch operation during backoff.
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(repairableValue, nil)
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, 1, rechecks, "backoff keeps repair and recheck bounded")

	// A failed replacement can be retried once the original backoff expires.
	now = now.Add(2 * time.Second)
	mockDCGM.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).Return(repairableValue, nil)
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	mockDCGM.EXPECT().UpdateAllFields().Return(nil)
	mockDCGM.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).Return([]dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 0),
	}, nil)
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	assert.Equal(t, "0", got[counter][0].Value)
	assert.False(t, collector.profilingRepairPending)
	assert.Equal(t, 1, rechecks)
	collector.Cleanup()
}

// TestDCGMCollectorFatalErrorPrecedesProfilingRepair verifies existing fatal-status ordering.
func TestDCGMCollectorFatalErrorPrecedesProfilingRepair(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })
	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	counter := testProfilingCounter()
	deviceInfo := testGPUDeviceInfo(ctrl)
	watchList := *devicewatchlistmanager.NewWatchList(
		deviceInfo, []dcgm.Short{counter.FieldID}, nil, devicewatcher.NewDeviceWatcher(), 1000,
	)
	collector := &DCGMCollector{
		counters:              []counters.Counter{counter},
		deviceWatchList:       watchList,
		profilingStaleWindows: map[dcgm.Short]time.Duration{counter.FieldID: 2 * time.Second},
		profilingSamples:      make(map[profilingSampleKey]profilingSample),
	}
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(nil, &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID})

	_, err := collector.GetMetrics()
	require.Error(t, err)
	assert.True(t, dcgmerrors.IsFatalScrapeError(err))
}

// TestDCGMCollectorConcurrentScrapesPerformOneRepair verifies lifecycle serialization.
func TestDCGMCollectorConcurrentScrapesPerformOneRepair(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)
	deviceInfo := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	counter := testProfilingCounter()

	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }

	// Seed one stale stream before starting concurrent scrapes.
	staleValue := []dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 0),
	}
	freshValue := []dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 0),
	}
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(staleValue, nil)
	_, err := collector.GetMetrics()
	require.NoError(t, err)
	now = now.Add(2 * time.Second)

	// The first scrape repairs and retries; the serialized second scrape sees fresh data.
	firstStaleRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(staleValue, nil)
	rewatch := watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil)
	update := mockDCGM.EXPECT().UpdateAllFields().Return(nil)
	retryRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(freshValue, nil)
	secondScrapeRead := mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Return(freshValue, nil)
	gomock.InOrder(firstStaleRead, rewatch, update, retryRead, secondScrapeRead)

	// Release both callers together to exercise the collector mutex.
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := collector.GetMetrics()
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	collector.Cleanup()
}

func TestDCGMCollectorGetMetricsTimestamps(t *testing.T) {
	const sourceTimestamp int64 = 1_700_000_000_123_456
	const readTimestamp int64 = 1_800_000_000_123_456
	tests := []struct {
		name       string
		fieldCount int
		gpuCount   int
		source     []int64
		want       []int64
	}{
		{name: "source timestamp", fieldCount: 1, gpuCount: 1, source: []int64{sourceTimestamp}, want: []int64{sourceTimestamp}},
		{name: "zero uses read time", fieldCount: 1, gpuCount: 1, source: []int64{0}, want: []int64{readTimestamp}},
		{name: "mixed fields", fieldCount: 2, gpuCount: 1, source: []int64{sourceTimestamp, 0}, want: []int64{sourceTimestamp, readTimestamp}},
		{name: "multiple entities", fieldCount: 1, gpuCount: 2, source: []int64{sourceTimestamp, 0}, want: []int64{sourceTimestamp, readTimestamp}},
		{name: "multiple native batches", fieldCount: 129, gpuCount: 1, source: []int64{0, sourceTimestamp}, want: []int64{readTimestamp, sourceTimestamp}},
		{name: "negative source", fieldCount: 1, gpuCount: 1, source: []int64{-1}, want: []int64{-1}},
		{name: "maximum source", fieldCount: 1, gpuCount: 1, source: []int64{1<<63 - 1}, want: []int64{1<<63 - 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			info := mockdeviceinfo.NewMockProvider(ctrl)
			info.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
			info.EXPECT().GPUCount().Return(uint(tt.gpuCount)).AnyTimes()

			fields := make([]dcgm.Short, tt.fieldCount)
			selectedCounters := make([]counters.Counter, tt.fieldCount)
			inputs := make([][]dcgm.FieldValue_v1, tt.gpuCount)
			for gpu := range tt.gpuCount {
				info.EXPECT().GPU(uint(gpu)).Return(deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: uint(gpu)}}).AnyTimes()
				inputs[gpu] = make([]dcgm.FieldValue_v1, tt.fieldCount)
				for i := range fields {
					fields[i] = dcgm.Short(i + 1)
					selectedCounters[i] = counters.Counter{FieldID: fields[i], FieldName: fmt.Sprintf("FIELD_%d", fields[i]), PromType: "gauge"}
					value := int64FieldValue(fields[i], 42)
					value.TS = tt.source[(gpu*tt.fieldCount+i)%len(tt.source)]
					inputs[gpu][i] = value
				}
				for start := 0; start < tt.fieldCount; start += 128 {
					end := min(start+128, tt.fieldCount)
					client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(gpu), fields[start:end]).Return(inputs[gpu][start:end], nil)
				}
			}
			clockCalls := 0
			collector := &DCGMCollector{
				client:          client,
				counters:        selectedCounters,
				deviceWatchList: *devicewatchlistmanager.NewWatchList(info, fields, nil, devicewatcher.NewDeviceWatcher(), 1),
				now: func() time.Time {
					clockCalls++
					return time.Unix(1_800_000_000, 123_456_789)
				},
			}

			got, err := collector.GetMetrics()

			require.NoError(t, err)
			assert.Equal(t, 1, clockCalls)
			require.Len(t, got, tt.fieldCount)
			for index := range tt.gpuCount * tt.fieldCount {
				gpu, i := index/tt.fieldCount, index%tt.fieldCount
				counter := selectedCounters[i]
				require.Len(t, got[counter], tt.gpuCount)
				assert.Equal(t, tt.want[index%len(tt.want)], got[counter][gpu].Timestamp, "GPU %d field %d", gpu, counter.FieldID)
				assert.Equal(t, tt.source[index%len(tt.source)], inputs[gpu][i].TS, "native timestamp must remain unchanged")
			}
		})
	}
}

// TestDCGMCollectorGetMetricsSuccessAndFailure returns sampled GPU metrics on success and no partial result on query failure.
func TestDCGMCollectorGetMetricsSuccessAndFailure(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	counter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	gpuInfo := deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{
			GPU:         0,
			UUID:        "GPU-0",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA T400 4GB"},
			PCI:         dcgm.PCIInfo{BusID: "0000:00:01.0"},
		},
	}
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(0)).Return(gpuInfo).AnyTimes()
	watchList := *devicewatchlistmanager.NewWatchList(
		deviceInfo,
		[]dcgm.Short{counter.FieldID},
		nil,
		devicewatcher.NewDeviceWatcher(),
		1,
	)

	t.Run("success", func(t *testing.T) {
		mockDCGM.EXPECT().
			EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
			Return([]dcgm.FieldValue_v1{int64FieldValue(counter.FieldID, 42)}, nil)

		collector := &DCGMCollector{
			counters:        []counters.Counter{counter},
			deviceWatchList: watchList,
			hostname:        "host-a",
		}

		got, err := collector.GetMetrics()

		require.NoError(t, err)
		require.Len(t, got[counter], 1)
		assert.Equal(t, "42", got[counter][0].Value)
		assert.Equal(t, "GPU-0", got[counter][0].GPUUUID)
	})

	t.Run("dcgm error is returned", func(t *testing.T) {
		mockDCGM.EXPECT().
			EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
			Return(nil, assert.AnError)

		collector := &DCGMCollector{
			counters:        []counters.Counter{counter},
			deviceWatchList: watchList,
			hostname:        "host-a",
		}

		got, err := collector.GetMetrics()

		require.ErrorIs(t, err, assert.AnError)
		assert.Nil(t, got)
	})
}

// TestDCGMCollectorGetMetricsFetchesLabelFieldsForMetricLabels checks that label fields are read in the same
// request as metric fields and added to the metric series as labels.
func TestDCGMCollectorGetMetricsFetchesLabelFieldsForMetricLabels(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	metricCounter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	labelCounter := counters.Counter{
		FieldID:   dcgm.DCGM_FI_DRIVER_VERSION,
		FieldName: "DCGM_FI_DRIVER_VERSION",
		PromType:  "label",
	}
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{GPU: 0, UUID: "GPU-0"},
	}).AnyTimes()

	watchList := *devicewatchlistmanager.NewWatchList(
		deviceInfo,
		[]dcgm.Short{metricCounter.FieldID},
		[]dcgm.Short{labelCounter.FieldID},
		devicewatcher.NewDeviceWatcher(),
		1,
	)
	collector := &DCGMCollector{
		counters:        []counters.Counter{metricCounter, labelCounter},
		deviceWatchList: watchList,
		hostname:        "host-a",
	}

	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{metricCounter.FieldID, labelCounter.FieldID}).
		Return([]dcgm.FieldValue_v1{
			int64FieldValue(metricCounter.FieldID, 42),
			stringFieldValue(labelCounter.FieldID, "555.55"),
		}, nil)

	got, err := collector.GetMetrics()

	require.NoError(t, err)
	require.Len(t, got[metricCounter], 1)
	assert.Equal(t, map[string]string{"DCGM_FI_DRIVER_VERSION": "555.55"}, got[metricCounter][0].Labels)
}

// TestDCGMCollectorGetMetricsReadsComputeInstanceFieldsAtSupportedScopes checks
// that whole GPUs and compute instances read the field and a label-only GPU
// instance is skipped. Samples without a timestamp use the scrape time.
func TestDCGMCollectorGetMetricsReadsComputeInstanceFieldsAtSupportedScopes(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	counter := counters.Counter{
		FieldID:   dcgm.DCGM_FI_DEV_FB_USED,
		FieldName: "DCGM_FI_DEV_FB_USED",
		PromType:  "gauge",
	}
	labelCounter := counters.Counter{
		FieldID:   dcgm.DCGM_FI_DRIVER_VERSION,
		FieldName: "DCGM_FI_DRIVER_VERSION",
		PromType:  "label",
	}
	instance := deviceinfo.GPUInstanceInfo{
		Info:        dcgm.MigEntityInfo{NvmlInstanceId: 3},
		ProfileName: "1g.10gb",
		EntityId:    7,
		ComputeInstances: []deviceinfo.ComputeInstanceInfo{
			{InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 0}, EntityId: 21},
			{InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 1}, EntityId: 22},
		},
	}
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(2)).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{
			GPU:         0,
			UUID:        "GPU-0",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA B200"},
		},
		GPUInstances: []deviceinfo.GPUInstanceInfo{instance},
	}).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(1)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{
			GPU:         1,
			UUID:        "GPU-1",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA B200"},
		},
	}).AnyTimes()
	watchList := gpuWatchListFor(t, mockDCGM, deviceInfo, counters.CounterList{counter, labelCounter}, 1)

	// The GPU instance holds no metric field, so it is not read at all.
	// A whole GPU keeps the complete pre-4.8.4 field set even though DCGM
	// classifies framebuffer fields at compute-instance scope.
	gpuSample := int64FieldValue(counter.FieldID, 230)
	gpuSample.TS = 230
	ciSample := int64FieldValue(counter.FieldID, 100)
	ciSample.TS = 100
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(1), []dcgm.Short{counter.FieldID, labelCounter.FieldID}).
		Return([]dcgm.FieldValue_v1{
			gpuSample,
			stringFieldValue(labelCounter.FieldID, "555.55"),
		}, nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU_CI, uint(21), []dcgm.Short{counter.FieldID, labelCounter.FieldID}).
		Return([]dcgm.FieldValue_v1{
			ciSample,
			stringFieldValue(labelCounter.FieldID, "555.55"),
		}, nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU_CI, uint(22), []dcgm.Short{counter.FieldID, labelCounter.FieldID}).
		Return([]dcgm.FieldValue_v1{
			int64FieldValue(counter.FieldID, 200),
			stringFieldValue(labelCounter.FieldID, "555.55"),
		}, nil)

	collector := &DCGMCollector{
		counters:        []counters.Counter{counter, labelCounter},
		deviceWatchList: watchList,
		hostname:        "host-a",
		now:             func() time.Time { return time.Unix(100, 123_456_789) },
	}

	got, err := collector.GetMetrics()

	require.NoError(t, err)
	require.Len(t, got[counter], 3)
	assert.Equal(t, "230", got[counter][0].Value)
	assert.Equal(t, int64(230), got[counter][0].Timestamp)
	assert.Empty(t, got[counter][0].GPUComputeInstanceID)
	assert.Empty(t, got[counter][0].GPUInstanceID)
	assert.Equal(t, map[string]string{"DCGM_FI_DRIVER_VERSION": "555.55"}, got[counter][0].Labels)
	assert.Equal(t, "100", got[counter][1].Value)
	assert.Equal(t, int64(100), got[counter][1].Timestamp)
	assert.Equal(t, "0", got[counter][1].GPUComputeInstanceID)
	assert.Equal(t, "3", got[counter][1].GPUInstanceID)
	assert.Equal(t, "1g.10gb", got[counter][1].MigProfile)
	assert.Equal(t, "200", got[counter][2].Value)
	assert.Equal(t, int64(100_123_456), got[counter][2].Timestamp)
	assert.Equal(t, "1", got[counter][2].GPUComputeInstanceID)
}

// TestDCGMCollectorGetMetricsReadsDirectXIDFieldsAtAllScopes checks that an XID field is read for the whole GPU,
// the GPU instance, and the compute instance, giving one series each, all stamped with the scrape time taken
// before the reads.
func TestDCGMCollectorGetMetricsReadsDirectXIDFieldsAtAllScopes(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	counter := counters.Counter{
		FieldID:   dcgm.DCGM_FI_DEV_XID_ERRORS,
		FieldName: "DCGM_FI_DEV_XID_ERRORS",
		PromType:  "gauge",
	}
	instance := deviceinfo.GPUInstanceInfo{
		Info:        dcgm.MigEntityInfo{NvmlInstanceId: 3},
		ProfileName: "1g.10gb",
		EntityId:    7,
		ComputeInstances: []deviceinfo.ComputeInstanceInfo{
			{InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 0}, EntityId: 21},
		},
	}
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
	deviceInfo.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{
			GPU:         0,
			UUID:        "GPU-0",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA B200"},
		},
		GPUInstances: []deviceinfo.GPUInstanceInfo{instance},
	}).AnyTimes()
	watchList := gpuWatchListFor(t, mockDCGM, deviceInfo, counters.CounterList{counter}, 1)

	now := time.Unix(100, 123_456_789)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).
		Do(func(dcgm.Field_Entity_Group, uint, []dcgm.Short) { now = now.Add(time.Second) }).
		Return([]dcgm.FieldValue_v1{int64FieldValue(counter.FieldID, 79)}, nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU_I, uint(7), []dcgm.Short{counter.FieldID}).
		Return([]dcgm.FieldValue_v1{int64FieldValue(counter.FieldID, 31)}, nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU_CI, uint(21), []dcgm.Short{counter.FieldID}).
		Return([]dcgm.FieldValue_v1{int64FieldValue(counter.FieldID, 48)}, nil)

	collector := &DCGMCollector{
		counters:        []counters.Counter{counter},
		deviceWatchList: watchList,
		hostname:        "host-a",
		now:             func() time.Time { return now },
	}

	got, err := collector.GetMetrics()

	require.NoError(t, err)
	require.Len(t, got[counter], 3)
	valuesByScope := make(map[string]string)
	for _, metric := range got[counter] {
		valuesByScope[metric.GPUInstanceID+":"+metric.GPUComputeInstanceID] = metric.Value
		assert.Equal(t, int64(100_123_456), metric.Timestamp)
	}
	assert.Equal(t, map[string]string{
		":":   "79",
		"3:":  "31",
		"3:0": "48",
	}, valuesByScope)
}

// levelResolvingInstaller resolves fields with the entity levels DCGM
// declares and installs watches through the embedded result watcher.
type levelResolvingInstaller struct {
	devicewatcher.Watcher
	devicewatcher.ResultWatcher
}

// gpuWatchListWith builds the GPU watch list that startup builds for
// configured on info, with the entity levels DCGM declares and the default
// watch policy. A DCGM client made on ctrl answers the field metadata lookups,
// and installer installs the list's watches. Fields without a recorded DCGM
// level are left out, as startup leaves out fields DCGM does not know.
func gpuWatchListWith(
	ctrl *gomock.Controller, info deviceinfo.Provider, configured counters.CounterList,
	installer devicewatcher.ResultWatcher, collectInterval int64,
) (devicewatchlistmanager.WatchList, error) {
	client := mockdcgm.NewMockDCGM(ctrl)
	testutils.ExpectFieldEntityLevels(client)
	resolver := devicewatcher.NewDeviceWatcherWithClient(client)

	list, err := devicewatchlistmanager.NewWatchListManager(configured, &appconfig.Config{}).WatchListFor(
		dcgm.FE_GPU, info, levelResolvingInstaller{Watcher: resolver, ResultWatcher: installer}, collectInterval)
	if err != nil {
		return devicewatchlistmanager.WatchList{}, err
	}
	return *list, nil
}

// gpuWatchListFor builds the GPU watch list that startup builds for
// configured on info, with the entity levels DCGM declares and the default
// watch policy. client answers the field metadata lookups and backs the list's
// watches.
func gpuWatchListFor(
	t *testing.T, client *mockdcgm.MockDCGM, info deviceinfo.Provider, configured counters.CounterList, collectInterval int64,
) devicewatchlistmanager.WatchList {
	t.Helper()
	testutils.ExpectFieldEntityLevels(client)

	list, err := devicewatchlistmanager.NewWatchListManager(configured, &appconfig.Config{}).WatchListFor(
		dcgm.FE_GPU, info, devicewatcher.NewDeviceWatcherWithClient(client), collectInterval)
	require.NoError(t, err)
	return *list
}

// TestDCGMCollectorLatestValuesBatchesLargeFieldSets verifies collectors can
// scrape field sets at, just above, and several times the DCGM request limit.
func TestDCGMCollectorLatestValuesBatchesLargeFieldSets(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	for _, tt := range []struct {
		name       string
		fieldCount int
	}{
		{name: "exactly one batch", fieldCount: devicewatchlistmanager.MaxReadFields},
		{name: "one field over", fieldCount: devicewatchlistmanager.MaxReadFields + 1},
		{name: "multiple batches", fieldCount: 300},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)

			fields := make([]dcgm.Short, tt.fieldCount)
			for index := range fields {
				fields[index] = dcgm.Short(index + 1)
			}
			values := make([]dcgm.FieldValue_v1, len(fields))
			for index, fieldID := range fields {
				values[index] = dcgm.FieldValue_v1{FieldID: fieldID}
			}
			watchList := *devicewatchlistmanager.NewWatchList(nil, fields, nil, nil, 1)
			collector := &DCGMCollector{deviceWatchList: watchList}

			for start := 0; start < len(fields); start += devicewatchlistmanager.MaxReadFields {
				end := min(start+devicewatchlistmanager.MaxReadFields, len(fields))
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields[start:end]).
					Return(values[start:end], nil)
			}

			got, err := collector.latestValuesForBatches(dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}, devicewatchlistmanager.ReadFieldBatches(fields), len(fields))

			require.NoError(t, err)
			gotFieldIDs := make([]dcgm.Short, len(got))
			for index, value := range got {
				gotFieldIDs[index] = value.FieldID
			}
			assert.Equal(t, fields, gotFieldIDs)
		})
	}
}

// TestDCGMCollectorLatestValuesBatchesLargeLinkFieldSets verifies the link API
// receives the same bounded batches while preserving parent-entity identity.
func TestDCGMCollectorLatestValuesBatchesLargeLinkFieldSets(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	fields := make([]dcgm.Short, 200)
	for index := range fields {
		fields[index] = dcgm.Short(index + 1)
	}
	values := make([]dcgm.FieldValue_v1, len(fields))
	for index, fieldID := range fields {
		values[index] = dcgm.FieldValue_v1{FieldID: fieldID}
	}
	watchList := *devicewatchlistmanager.NewWatchList(nil, fields, nil, nil, 1)
	collector := &DCGMCollector{deviceWatchList: watchList}

	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_LINK, uint(1025), fields[:devicewatchlistmanager.MaxReadFields]).
		Return(values[:devicewatchlistmanager.MaxReadFields], nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_LINK, uint(1025), fields[devicewatchlistmanager.MaxReadFields:]).
		Return(values[devicewatchlistmanager.MaxReadFields:], nil)

	got, err := collector.latestValuesForBatches(dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK, EntityId: 1025}, devicewatchlistmanager.ReadFieldBatches(fields), len(fields))

	require.NoError(t, err)
	gotFieldIDs := make([]dcgm.Short, len(got))
	for index, value := range got {
		gotFieldIDs[index] = value.FieldID
	}
	assert.Equal(t, fields, gotFieldIDs)
}

// TestDCGMCollectorLatestValuesAddsBatchFailureContext verifies scrape errors
// identify the failed entity and field slice while preserving the DCGM cause.
func TestDCGMCollectorLatestValuesAddsBatchFailureContext(t *testing.T) {
	realDCGM := dcgmprovider.Client()
	t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

	ctrl := gomock.NewController(t)
	mockDCGM := mockdcgm.NewMockDCGM(ctrl)
	dcgmprovider.SetClient(mockDCGM)

	fields := make([]dcgm.Short, devicewatchlistmanager.MaxReadFields+1)
	for index := range fields {
		fields[index] = dcgm.Short(index + 1)
	}
	watchList := *devicewatchlistmanager.NewWatchList(nil, fields, nil, nil, 1)
	collector := &DCGMCollector{deviceWatchList: watchList}
	batchErr := fmt.Errorf("DCGM batch failed")
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(7), fields[:devicewatchlistmanager.MaxReadFields]).
		Return(make([]dcgm.FieldValue_v1, devicewatchlistmanager.MaxReadFields), nil)
	mockDCGM.EXPECT().
		EntityGetLatestValues(dcgm.FE_GPU, uint(7), fields[devicewatchlistmanager.MaxReadFields:]).
		Return(nil, batchErr)

	_, err := collector.latestValuesForBatches(dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 7}, devicewatchlistmanager.ReadFieldBatches(fields), len(fields))

	require.Error(t, err)
	assert.ErrorIs(t, err, batchErr)
	assert.Contains(t, err.Error(), fmt.Sprintf(
		"entity group %d entity 7 field batch [128:129]",
		dcgm.FE_GPU,
	))
}

// TestNewDCGMCollectorValidationAndNilConfig checks that an empty watch list is rejected with
// "deviceWatchList is empty", and that a non-empty list with a nil config still builds a collector with the
// given hostname.
func TestNewDCGMCollectorValidationAndNilConfig(t *testing.T) {
	_, err := NewDCGMCollector(nil, "host-a", &appconfig.Config{}, devicewatchlistmanager.WatchList{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deviceWatchList is empty")

	info := mockdeviceinfo.NewMockProvider(gomock.NewController(t))
	info.EXPECT().InfoType().Return(dcgm.FE_GPU).AnyTimes()
	watchList := *devicewatchlistmanager.NewWatchList(
		info,
		[]dcgm.Short{150},
		nil,
		nil,
		1,
	)
	got, err := NewDCGMCollector([]counters.Counter{{FieldID: 150}}, "host-a", nil, watchList)
	require.NoError(t, err)
	assert.Equal(t, "host-a", got.hostname)
}

// TestDCGMCollectorGetMetricsEntityBranches assigns switch, CPU, and CPU-core samples to their matching identity fields.
func TestDCGMCollectorGetMetricsEntityBranches(t *testing.T) {
	tests := []struct {
		name       string
		infoType   dcgm.Field_Entity_Group
		setupInfo  func(*mockdeviceinfo.MockProvider)
		expectDCGM func(*mockdcgm.MockDCGM, dcgm.Short)
		assertion  func(*testing.T, Metric)
	}{
		{
			name:     "switch entity",
			infoType: dcgm.FE_SWITCH,
			setupInfo: func(info *mockdeviceinfo.MockProvider) {
				info.EXPECT().Switches().Return([]deviceinfo.SwitchInfo{{EntityId: 3}}).AnyTimes()
				info.EXPECT().IsSwitchWatched(uint(3)).Return(true).AnyTimes()
			},
			expectDCGM: func(mockDCGM *mockdcgm.MockDCGM, fieldID dcgm.Short) {
				sample := int64FieldValue(fieldID, 11)
				sample.TS = 11
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_SWITCH, uint(3), []dcgm.Short{fieldID}).
					Return([]dcgm.FieldValue_v1{sample}, nil)
			},
			assertion: func(t *testing.T, got Metric) {
				assert.Equal(t, "11", got.Value)
				assert.Equal(t, int64(11), got.Timestamp)
				assert.Equal(t, "nvswitch3", got.NvSwitch)
				assert.Empty(t, got.NvLink)
			},
		},
		{
			name:     "switch nvlink entity",
			infoType: dcgm.FE_LINK,
			setupInfo: func(info *mockdeviceinfo.MockProvider) {
				info.EXPECT().GPUCount().Return(uint(0)).AnyTimes()
				info.EXPECT().Switches().Return([]deviceinfo.SwitchInfo{{
					EntityId: 3,
					NvLinks:  []dcgm.NvLinkStatus{{Index: 4, State: dcgm.LS_UP, ParentId: 3, ParentType: dcgm.FE_SWITCH}},
				}}).AnyTimes()
				info.EXPECT().IsSwitchWatched(uint(3)).Return(true).AnyTimes()
				info.EXPECT().IsLinkWatched(uint(4), uint(3)).Return(true).AnyTimes()
			},
			expectDCGM: func(mockDCGM *mockdcgm.MockDCGM, fieldID dcgm.Short) {
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_LINK, uint(50332675), []dcgm.Short{fieldID}).
					Return([]dcgm.FieldValue_v1{int64FieldValue(fieldID, 12)}, nil)
			},
			assertion: func(t *testing.T, got Metric) {
				assert.Equal(t, "12", got.Value)
				assert.Equal(t, "nvswitch3", got.NvSwitch)
				assert.Equal(t, "4", got.NvLink)
				assert.Equal(t, int64(100_123_456), got.Timestamp)
			},
		},
		{
			name:     "cpu entity",
			infoType: dcgm.FE_CPU,
			setupInfo: func(info *mockdeviceinfo.MockProvider) {
				info.EXPECT().CPUs().Return([]deviceinfo.CPUInfo{{EntityId: 2, Serial: "CPU-SERIAL-123"}}).AnyTimes()
				info.EXPECT().IsCPUWatched(uint(2)).Return(true).AnyTimes()
			},
			expectDCGM: func(mockDCGM *mockdcgm.MockDCGM, fieldID dcgm.Short) {
				sample := int64FieldValue(fieldID, 22)
				sample.TS = 22
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_CPU, uint(2), []dcgm.Short{fieldID}).
					Return([]dcgm.FieldValue_v1{sample}, nil)
			},
			assertion: func(t *testing.T, got Metric) {
				assert.Equal(t, "22", got.Value)
				assert.Equal(t, int64(22), got.Timestamp)
				assert.Equal(t, "2", got.CPU)
				assert.Equal(t, "CPU-SERIAL-123", got.CPUSerial)
			},
		},
		{
			name:     "cpu core entity",
			infoType: dcgm.FE_CPU_CORE,
			setupInfo: func(info *mockdeviceinfo.MockProvider) {
				info.EXPECT().CPUs().Return([]deviceinfo.CPUInfo{{EntityId: 2, Cores: []uint{11}, Serial: "CPU-SERIAL-123"}}).AnyTimes()
				info.EXPECT().IsCPUWatched(uint(2)).Return(true).AnyTimes()
				info.EXPECT().IsCoreWatched(uint(11), uint(2)).Return(true).AnyTimes()
			},
			expectDCGM: func(mockDCGM *mockdcgm.MockDCGM, fieldID dcgm.Short) {
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_CPU_CORE, uint(11), []dcgm.Short{fieldID}).
					Return([]dcgm.FieldValue_v1{int64FieldValue(fieldID, 23)}, nil)
			},
			assertion: func(t *testing.T, got Metric) {
				assert.Equal(t, "23", got.Value)
				assert.Equal(t, int64(100_123_456), got.Timestamp)
				assert.Equal(t, "2", got.CPU)
				assert.Equal(t, "11", got.CPUCore)
				assert.Equal(t, "2", got.GPUDevice)
				assert.Empty(t, got.CPUSerial)
			},
		},
		{
			name:     "gpu nvlink entity",
			infoType: dcgm.FE_LINK,
			setupInfo: func(info *mockdeviceinfo.MockProvider) {
				info.EXPECT().GPUCount().Return(uint(1)).AnyTimes()
				info.EXPECT().GPU(uint(0)).Return(deviceinfo.GPUInfo{
					DeviceInfo: dcgm.Device{
						GPU:         0,
						UUID:        "GPU-0",
						Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA T400 4GB"},
					},
					NvLinks: []dcgm.NvLinkStatus{{
						Index:      4,
						State:      dcgm.LS_UP,
						ParentId:   0,
						ParentType: dcgm.FE_GPU,
					}},
				}).AnyTimes()
				info.EXPECT().Switches().Return(nil).AnyTimes()
			},
			expectDCGM: func(mockDCGM *mockdcgm.MockDCGM, fieldID dcgm.Short) {
				sample := int64FieldValue(fieldID, 33)
				sample.TS = 33
				mockDCGM.EXPECT().
					EntityGetLatestValues(dcgm.FE_LINK, uint(1025), []dcgm.Short{fieldID}).
					Return([]dcgm.FieldValue_v1{sample}, nil)
			},
			assertion: func(t *testing.T, got Metric) {
				assert.Equal(t, "33", got.Value)
				assert.Equal(t, int64(33), got.Timestamp)
				assert.Equal(t, "4", got.NvLink)
				assert.Equal(t, "GPU-0", got.GPUUUID)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			realDCGM := dcgmprovider.Client()
			t.Cleanup(func() { dcgmprovider.SetClient(realDCGM) })

			ctrl := gomock.NewController(t)
			mockDCGM := mockdcgm.NewMockDCGM(ctrl)
			dcgmprovider.SetClient(mockDCGM)

			counter := counters.Counter{FieldID: 150, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
			deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
			deviceInfo.EXPECT().InfoType().Return(tt.infoType).AnyTimes()
			tt.setupInfo(deviceInfo)
			tt.expectDCGM(mockDCGM, counter.FieldID)

			watchList := *devicewatchlistmanager.NewWatchList(
				deviceInfo,
				[]dcgm.Short{counter.FieldID},
				nil,
				devicewatcher.NewDeviceWatcher(),
				1,
			)
			collector := &DCGMCollector{
				counters:        []counters.Counter{counter},
				deviceWatchList: watchList,
				hostname:        "host-a",
				now:             func() time.Time { return time.Unix(100, 123_456_789) },
			}

			got, err := collector.GetMetrics()

			require.NoError(t, err)
			require.Len(t, got[counter], 1)
			tt.assertion(t, got[counter][0])
		})
	}
}

// TestCPUSerialForEntityReturnsEmptyWhenMissing checks that cpuSerialForEntity returns an empty string for a CPU
// ID that the device info does not list.
func TestCPUSerialForEntityReturnsEmptyWhenMissing(t *testing.T) {
	ctrl := gomock.NewController(t)
	info := mockdeviceinfo.NewMockProvider(ctrl)
	info.EXPECT().CPUs().Return([]deviceinfo.CPUInfo{
		{EntityId: 2, Serial: "CPU-SERIAL-123"},
	})

	assert.Empty(t, cpuSerialForEntity(info, 9))
}

// TestToSwitchMetric converts samples for a switch link and checks the value, link and switch names, hostname
// and old-namespace UUID label name. A label sample without data does not replace an earlier label value, and
// a field with no counter is ignored.
func TestToSwitchMetric(t *testing.T) {
	labelCounter := counters.Counter{FieldID: 1, FieldName: "switch_label", PromType: "label"}
	valueCounter := counters.Counter{FieldID: 2, FieldName: "switch_temp", PromType: "gauge"}
	unavailableLabel := stringFieldValue(labelCounter.FieldID, "should-not-overwrite")
	unavailableLabel.Status = dcgm.DCGM_ST_NO_DATA
	metrics := MetricsByCounter{}
	collector := &DCGMCollector{counters: []counters.Counter{labelCounter, valueCounter}, useOldNamespace: true, hostname: "host-a"}
	mi := devicemonitoring.Info{
		Entity:     dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK, EntityId: 3},
		ParentId:   9,
		ParentType: dcgm.FE_SWITCH,
	}

	collector.toSwitchMetric(metrics, []dcgm.FieldValue_v1{
		stringFieldValue(labelCounter.FieldID, "fabric-a"),
		unavailableLabel,
		int64FieldValue(valueCounter.FieldID, 77),
		int64FieldValue(999, 1), // adversarial: field not configured
	}, mi, 0, nil)

	require.Len(t, metrics[valueCounter], 1)
	got := metrics[valueCounter][0]
	assert.Equal(t, "77", got.Value)
	assert.Equal(t, "uuid", got.UUID)
	assert.Equal(t, "3", got.NvLink)
	assert.Equal(t, "nvswitch9", got.NvSwitch)
	assert.Equal(t, "host-a", got.Hostname)
	assert.Equal(t, map[string]string{"switch_label": "fabric-a"}, got.Labels)
}

// TestToSwitchMetricUsesEntityIDForEachSwitch verifies that FE_SWITCH metrics
// retain distinct switch identities instead of their shared parent ID.
func TestToSwitchMetricUsesEntityIDForEachSwitch(t *testing.T) {
	valueCounter := counters.Counter{FieldID: 2, FieldName: "switch_temp", PromType: "gauge"}
	metrics := MetricsByCounter{}
	collector := &DCGMCollector{counters: []counters.Counter{valueCounter}, hostname: "host-a"}

	for _, sample := range []struct {
		entityID uint
		value    byte
	}{{entityID: 0, value: 40}, {entityID: 3, value: 43}} {
		collector.toSwitchMetric(metrics, []dcgm.FieldValue_v1{
			int64FieldValue(valueCounter.FieldID, sample.value),
		}, devicemonitoring.Info{
			Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_SWITCH, EntityId: sample.entityID},
		}, 0, nil)
	}

	require.Len(t, metrics[valueCounter], 2)
	assert.Equal(t, "nvswitch0", metrics[valueCounter][0].NvSwitch)
	assert.Equal(t, "nvswitch3", metrics[valueCounter][1].NvSwitch)
	assert.Empty(t, metrics[valueCounter][0].NvLink)
	assert.Empty(t, metrics[valueCounter][1].NvLink)
}

// TestToCPUMetric verifies CPU and CPU-core samples preserve their distinct
// entity identities before the renderer assigns Prometheus labels.
func TestToCPUMetric(t *testing.T) {
	labelCounter := counters.Counter{FieldID: 1, FieldName: "cpu_label", PromType: "label"}
	valueCounter := counters.Counter{FieldID: 2, FieldName: "cpu_util", PromType: "gauge"}
	collector := &DCGMCollector{counters: []counters.Counter{labelCounter, valueCounter}, hostname: "host-a"}

	tests := []struct {
		name       string
		metricInfo devicemonitoring.Info
		cpuSerial  string
		wantCPU    string
		wantCore   string
	}{
		{
			name: "CPU entity has no core identity",
			metricInfo: devicemonitoring.Info{
				Entity:     dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_CPU, EntityId: 2},
				ParentType: dcgm.FE_NONE,
			},
			cpuSerial: "CPU-SERIAL-2",
			wantCPU:   "2",
		},
		{
			name: "CPU core preserves its CPU parent identity",
			metricInfo: devicemonitoring.Info{
				Entity:     dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_CPU_CORE, EntityId: 11},
				ParentId:   2,
				ParentType: dcgm.FE_CPU,
			},
			wantCPU:  "2",
			wantCore: "11",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := MetricsByCounter{}
			collector.toCPUMetric(metrics, []dcgm.FieldValue_v1{
				stringFieldValue(labelCounter.FieldID, "socket-a"),
				int64FieldValue(valueCounter.FieldID, 91),
			}, tt.metricInfo, tt.cpuSerial, 0, nil)

			require.Len(t, metrics[valueCounter], 1)
			got := metrics[valueCounter][0]
			assert.Equal(t, "91", got.Value)
			assert.Equal(t, "UUID", got.UUID)
			assert.Empty(t, got.UUIDLabelName)
			assert.Equal(t, tt.wantCPU, got.CPU)
			assert.Equal(t, tt.wantCore, got.CPUCore)
			assert.Equal(t, fmt.Sprintf("%d", tt.metricInfo.ParentId), got.GPUDevice)
			assert.Equal(t, map[string]string{"cpu_label": "socket-a"}, got.Labels)
			assert.Equal(t, tt.cpuSerial, got.CPUSerial)
		})
	}
}

// TestToGPUNvLinkMetric checks the fields of a GPU NVLink link series and that
// the model name follows the replace-blanks setting.
func TestToGPUNvLinkMetric(t *testing.T) {
	labelCounter := counters.Counter{FieldID: 1, FieldName: "link_label", PromType: "label"}
	valueCounter := counters.Counter{FieldID: 2, FieldName: "link_errors", PromType: "gauge"}
	mi := devicemonitoring.Info{
		Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK, EntityId: 5},
		DeviceInfo: dcgm.Device{
			GPU:  4,
			UUID: "GPU-4",
			Identifiers: dcgm.DeviceIdentifiers{
				Model: "NVIDIA T400 4GB",
			},
			PCI: dcgm.PCIInfo{BusID: "0000:04:00.0"},
		},
		ParentType: dcgm.FE_GPU,
	}

	testCases := []struct {
		name                     string
		replaceBlanksInModelName bool
		expectedGPUModelName     string
	}{
		{name: "blanks replaced", replaceBlanksInModelName: true, expectedGPUModelName: "NVIDIA-T400-4GB"},
		{name: "blanks kept", replaceBlanksInModelName: false, expectedGPUModelName: "NVIDIA T400 4GB"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			metrics := MetricsByCounter{}
			collector := &DCGMCollector{
				counters:                 []counters.Counter{labelCounter, valueCounter},
				hostname:                 "host-a",
				replaceBlanksInModelName: tc.replaceBlanksInModelName,
			}

			collector.toGPUNvLinkMetric(metrics, []dcgm.FieldValue_v1{
				stringFieldValue(labelCounter.FieldID, "link-a"),
				int64FieldValue(valueCounter.FieldID, 12),
			}, mi, 0, nil)

			require.Len(t, metrics[valueCounter], 1)
			got := metrics[valueCounter][0]
			assert.Equal(t, "12", got.Value)
			assert.Equal(t, "4", got.GPU)
			assert.Equal(t, "GPU-4", got.GPUUUID)
			assert.Equal(t, "5", got.NvLink)
			assert.Equal(t, "nvidia4", got.GPUDevice)
			assert.Equal(t, tc.expectedGPUModelName, got.GPUModelName)
			assert.Equal(t, "0000:04:00.0", got.GPUPCIBusID)
			assert.Equal(t, "host-a", got.Hostname)
			assert.Equal(t, map[string]string{"link_label": "link-a"}, got.Labels)
		})
	}
}

// TestToMetricWithMIGInstanceAndLabels converts samples for a GPU instance and checks that the metric carries
// the MIG profile, the NVML GPU instance ID, the label field value and the old-namespace UUID label name.
func TestToMetricWithMIGInstanceAndLabels(t *testing.T) {
	labelCounter := counters.Counter{FieldID: 1, FieldName: "driver", PromType: "label"}
	valueCounter := counters.Counter{FieldID: 2, FieldName: "gpu_temp", PromType: "gauge"}
	metrics := MetricsByCounter{}
	collector := &DCGMCollector{counters: []counters.Counter{labelCounter, valueCounter}, useOldNamespace: true, hostname: "host-a"}
	mi := devicemonitoring.Info{
		DeviceInfo: dcgm.Device{
			GPU:         2,
			UUID:        "GPU-2",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA A100"},
		},
		InstanceInfo: &deviceinfo.GPUInstanceInfo{
			Info:        dcgm.MigEntityInfo{NvmlInstanceId: 8},
			ProfileName: "1g.10gb",
		},
		ParentType: dcgm.FE_GPU,
	}

	collector.toMetric(metrics, []dcgm.FieldValue_v1{
		stringFieldValue(labelCounter.FieldID, "555.55"),
		int64FieldValue(valueCounter.FieldID, 64),
	}, mi, 0, nil)

	require.Len(t, metrics[valueCounter], 1)
	got := metrics[valueCounter][0]
	assert.Equal(t, "uuid", got.UUID)
	assert.Equal(t, "1g.10gb", got.MigProfile)
	assert.Equal(t, "8", got.GPUInstanceID)
	assert.Equal(t, map[string]string{"driver": "555.55"}, got.Labels)
}

// TestToMetricSuppressesCollectedHostnameLabelsWhenNoHostnameIsEnabled checks that a collector with no
// hostname drops both its hostname and a Hostname label read from DCGM, while a collector with a hostname
// keeps both.
func TestToMetricSuppressesCollectedHostnameLabelsWhenNoHostnameIsEnabled(t *testing.T) {
	hostnameCounter := counters.Counter{FieldID: 1, FieldName: "Hostname", PromType: "label"}
	valueCounter := counters.Counter{FieldID: 2, FieldName: "DCGM_FI_PROF_PIPE_TENSOR_ACTIVE", PromType: "gauge"}
	mi := devicemonitoring.Info{
		DeviceInfo: dcgm.Device{
			GPU:         0,
			UUID:        "GPU-0",
			Identifiers: dcgm.DeviceIdentifiers{Model: "NVIDIA GB200"},
		},
		ParentType: dcgm.FE_GPU,
	}

	t.Run("no hostname omits collected hostname label", func(t *testing.T) {
		metrics := MetricsByCounter{}
		collector := &DCGMCollector{counters: []counters.Counter{hostnameCounter, valueCounter}}

		collector.toMetric(metrics, []dcgm.FieldValue_v1{
			stringFieldValue(hostnameCounter.FieldID, "k3d-node"),
			int64FieldValue(valueCounter.FieldID, 7),
		}, mi, 0, nil)

		require.Len(t, metrics[valueCounter], 1)
		assert.Empty(t, metrics[valueCounter][0].Hostname)
		assert.NotContains(t, metrics[valueCounter][0].Labels, "Hostname")
	})

	t.Run("normal hostname keeps collected hostname label", func(t *testing.T) {
		metrics := MetricsByCounter{}
		collector := &DCGMCollector{counters: []counters.Counter{hostnameCounter, valueCounter}, hostname: "exporter-node"}

		collector.toMetric(metrics, []dcgm.FieldValue_v1{
			stringFieldValue(hostnameCounter.FieldID, "k3d-node"),
			int64FieldValue(valueCounter.FieldID, 7),
		}, mi, 0, nil)

		require.Len(t, metrics[valueCounter], 1)
		assert.Equal(t, "exporter-node", metrics[valueCounter][0].Hostname)
		assert.Equal(t, "k3d-node", metrics[valueCounter][0].Labels["Hostname"])
	})
}

// TestToString formats supported integer, double, and string values and skips failed, blank, or unsupported values.
func TestToString(t *testing.T) {
	tests := []struct {
		name  string
		value dcgm.FieldValue_v1
		want  string
	}{
		{
			name:  "positive integer",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_INT64, Value: createInt64ByteArray(42)},
			want:  "42",
		},
		{
			name:  "negative integer",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_INT64, Value: createInt64ByteArray(-42)},
			want:  "-42",
		},
		{
			name:  "double",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_DOUBLE, Value: createFloat64ByteArray(-3.5)},
			want:  "-3.500000",
		},
		{
			name:  "string",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_STRING, Value: createStringByteArray("value")},
			want:  "value",
		},
		{
			name:  "non-OK status",
			value: dcgm.FieldValue_v1{Status: dcgm.DCGM_ST_NOT_WATCHED, FieldType: dcgm.DCGM_FT_INT64},
			want:  skipDCGMValue,
		},
		{
			name:  "blank integer",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_INT64, Value: createInt64ByteArray(dcgm.DCGM_FT_INT64_BLANK)},
			want:  skipDCGMValue,
		},
		{
			name:  "blank double",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_DOUBLE, Value: createFloat64ByteArray(dcgm.DCGM_FT_FP64_BLANK)},
			want:  skipDCGMValue,
		},
		{
			name:  "blank string",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_STRING, Value: createStringByteArray(dcgm.DCGM_FT_STR_BLANK)},
			want:  skipDCGMValue,
		},
		{
			name:  "unsupported field type",
			value: dcgm.FieldValue_v1{FieldType: dcgm.DCGM_FT_BINARY},
			want:  skipDCGMValue,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, toString(test.value))
		})
	}
}

// TestProfilingRepairWaitsForUsableProgress preserves other streams through a pending repair.
func TestProfilingRepairWaitsForUsableProgress(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	deviceInfo := mockdeviceinfo.NewMockProvider(ctrl)
	deviceInfo.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
	deviceInfo.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
	deviceInfo.EXPECT().GPUCount().Return(uint(2)).AnyTimes()
	for gpu := uint(0); gpu < 2; gpu++ {
		deviceInfo.EXPECT().GPU(gpu).Return(deviceinfo.GPUInfo{
			DeviceInfo: dcgm.Device{GPU: gpu, UUID: fmt.Sprintf("GPU-%d", gpu)},
		}).AnyTimes()
	}
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), deviceInfo).Return(nil, nil, nil, nil).Times(2)
	profile := testProfilingCounter()
	other := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
	temperature := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	collector := newTestProfilingCollector(t, deviceInfo, watcher, time.Second, other, temperature)
	collector.client = client
	t.Cleanup(collector.Cleanup)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	rechecks := 0
	collector.SetTopologyRecheck(func() { rechecks++ })
	fields := []dcgm.Short{profile.FieldID, other.FieldID, temperature.FieldID}
	progress := int64(10)
	// Every scrape reads both entities, even when the first stream needs repair.
	read := func(value dcgm.FieldValue_v1) {
		progress++
		values := []dcgm.FieldValue_v1{
			profilingFieldValue(other.FieldID, dcgm.DCGM_ST_OK, progress, 7), int64FieldValue(temperature.FieldID, 42),
		}
		if value.FieldID != 0 {
			values = append(values, value)
		}
		client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return(values, nil)
		client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(1), fields).Return([]dcgm.FieldValue_v1{
			profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, progress, 8),
			profilingFieldValue(other.FieldID, dcgm.DCGM_ST_OK, progress, 9), int64FieldValue(temperature.FieldID, 43),
		}, nil)
	}
	valid := profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 10, 5)
	read(valid)
	_, err := collector.GetMetrics()
	require.NoError(t, err)
	now = now.Add(2 * time.Second)
	read(valid)
	client.EXPECT().UpdateAllFields().Return(nil)
	blank := profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 50, 0)
	binary.LittleEndian.PutUint64(blank.Value[:], uint64(dcgm.DCGM_FT_INT64_BLANK))
	read(blank)
	got, err := collector.GetMetrics()
	require.NoError(t, err)
	require.True(t, collector.profilingRepairPending)
	require.Len(t, got[profile], 1)
	assert.Equal(t, "GPU-1", got[profile][0].GPUUUID)
	assert.Len(t, got[other], 2)
	assert.Len(t, got[temperature], 2)
	assert.Zero(t, rechecks)
	key := profilingSampleKey{dcgm.FE_GPU, 0, profile.FieldID}
	assert.Equal(t, int64(10), collector.profilingSamples[key].timestamp)

	// Neither a blank nor an unchanged/regressing usable row completes repair.
	for _, value := range []dcgm.FieldValue_v1{
		blank,
		{}, // Missing rows also leave the original repair pending.
		profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 10, 6),
		profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 9, 6),
	} {
		now = now.Add(time.Second)
		read(value)
		got, err = collector.GetMetrics()
		require.NoError(t, err)
		assert.True(t, collector.profilingRepairPending)
		assert.Len(t, got[profile], 1)
		assert.Len(t, got[other], 2)
		assert.Len(t, got[temperature], 2)
		assert.Equal(t, int64(10), collector.profilingSamples[key].timestamp)
	}
	assert.Equal(t, 1, rechecks, "one recheck after expiry, no further native rearms")

	assert.NotContains(t, logs.String(), "Repaired stale DCGM profiling watch")
	read(profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 11, 0))
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	assert.False(t, collector.profilingRepairPending)
	require.Len(t, got[profile], 2)
	assert.Equal(t, "0", got[profile][0].Value)
	assert.Equal(t, int64(11), got[profile][0].Timestamp)
	assert.Empty(t, collector.profilingUnready)
	assert.Equal(t, 1, strings.Count(logs.String(), "Repaired stale DCGM profiling watch"))

	// Confirmed retirement removes both pending work and the old native baseline.
	collector.markProfilingUnready(key)
	collector.profilingRepairPending = true
	collector.Cleanup()
	assert.Contains(t, logs.String(), "Retired pending DCGM profiling watch repair")
	assert.Equal(t, 1, strings.Count(logs.String(), "Repaired stale DCGM profiling watch"))
	assert.False(t, collector.profilingRepairPending)
	assert.Empty(t, collector.profilingSamples)
	assert.Empty(t, collector.profilingUnready)
	assert.Nil(t, collector.observeProfilingSamples(dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}, []dcgm.FieldValue_v1{
		profilingFieldValue(profile.FieldID, dcgm.DCGM_ST_OK, 1, 0),
	}))
	assert.Equal(t, int64(1), collector.profilingSamples[key].timestamp)
}

// TestProfilingQualificationRetainsLastValidTimestamp checks the renderer's sentinel rules.
func TestProfilingQualificationRetainsLastValidTimestamp(t *testing.T) {
	field := dcgm.Short(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE)
	key := profilingSampleKey{dcgm.FE_GPU, 0, field}
	for _, tt := range []struct {
		name        string
		fieldType   uint
		bits        uint64
		status      int
		noTimestamp bool
	}{
		{name: "missing native timestamp", fieldType: dcgm.DCGM_FT_INT64, noTimestamp: true},
		{name: "NaN", fieldType: dcgm.DCGM_FT_DOUBLE, bits: math.Float64bits(math.NaN())},
		{name: "positive infinity", fieldType: dcgm.DCGM_FT_DOUBLE, bits: math.Float64bits(math.Inf(1))},
		{name: "negative infinity", fieldType: dcgm.DCGM_FT_DOUBLE, bits: math.Float64bits(math.Inf(-1))},
		{name: "int64 blank", fieldType: dcgm.DCGM_FT_INT64, bits: uint64(dcgm.DCGM_FT_INT64_BLANK)},
		{name: "int64 unsupported", fieldType: dcgm.DCGM_FT_INT64, bits: uint64(dcgm.DCGM_FT_INT64_NOT_SUPPORTED)},
		{name: "double blank", fieldType: dcgm.DCGM_FT_DOUBLE, bits: math.Float64bits(dcgm.DCGM_FT_FP64_BLANK)},
		{name: "double unavailable", fieldType: dcgm.DCGM_FT_DOUBLE, bits: math.Float64bits(dcgm.DCGM_FT_FP64_NOT_FOUND)},
		{name: "unavailable status", fieldType: dcgm.DCGM_FT_INT64, status: dcgm.DCGM_ST_NOT_SUPPORTED},
		{name: "unknown type", fieldType: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			collector := &DCGMCollector{profilingSamples: make(map[profilingSampleKey]profilingSample)}
			valid := profilingFieldValue(field, dcgm.DCGM_ST_OK, 10, 0)
			assert.Nil(t, collector.observeProfilingSample(key, valid, time.Second, now))
			collector.markProfilingUnready(key)
			invalid := profilingFieldValue(field, tt.status, 11, 0)
			invalid.FieldType = tt.fieldType
			if tt.noTimestamp {
				invalid.TS = 0
			}
			binary.LittleEndian.PutUint64(invalid.Value[:], tt.bits)
			assert.False(t, isUsableProfilingSample(invalid))
			unseeded := &DCGMCollector{profilingSamples: make(map[profilingSampleKey]profilingSample)}
			unseeded.observeProfilingSample(key, invalid, time.Second, now)
			assert.Empty(t, unseeded.profilingSamples, "invalid first rows cannot establish a native baseline")
			collector.observeProfilingSample(key, invalid, time.Second, now.Add(time.Second))
			assert.Equal(t, int64(10), collector.profilingSamples[key].timestamp)
			assert.Contains(t, collector.profilingUnready, key)
			valid.TS = 11
			assert.Nil(t, collector.observeProfilingSample(key, valid, time.Second, now.Add(time.Second)))
			assert.Empty(t, collector.profilingUnready)
			assert.Equal(t, int64(11), collector.profilingSamples[key].timestamp)
		})
	}
}

// TestProfilingRepairObservesEveryAffectedField requires all pending streams to recover.
func TestProfilingRepairObservesEveryAffectedField(t *testing.T) {
	fieldA, fieldB := dcgm.Short(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE), dcgm.Short(dcgm.DCGM_FI_PROF_SM_ACTIVE)
	entity := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	now := time.Unix(100, 0)
	collector := &DCGMCollector{
		profilingStaleWindows: map[dcgm.Short]time.Duration{fieldA: time.Second, fieldB: time.Second},
		profilingSamples:      make(map[profilingSampleKey]profilingSample),
		now:                   func() time.Time { return now },
	}
	values := []dcgm.FieldValue_v1{
		profilingFieldValue(fieldA, dcgm.DCGM_ST_OK, 10, 0),
		profilingFieldValue(fieldB, dcgm.DCGM_ST_OK, 10, 0),
	}
	require.Nil(t, collector.observeProfilingSamples(entity, values))
	now = now.Add(time.Second)
	require.NotNil(t, collector.observeProfilingSamples(entity, values))
	require.Len(t, collector.profilingUnready, 2)
	collector.profilingRepairPending = true
	collector.nextProfilingRepair = now.Add(time.Second)
	values[0].TS = 11
	collector.observeProfilingSamples(entity, values)
	collector.checkPendingProfilingRepair()
	assert.True(t, collector.profilingRepairPending)
	require.Len(t, collector.profilingUnready, 1)
	assert.Contains(t, collector.profilingUnready, profilingSampleKey{dcgm.FE_GPU, 0, fieldB})
	values[1].TS = 11
	collector.observeProfilingSamples(entity, values)
	collector.checkPendingProfilingRepair()
	assert.False(t, collector.profilingRepairPending)
}

// TestPendingProfilingRepairAdmitsFreshEvidence bounds retries without waiting for topology changes.
func TestPendingProfilingRepairAdmitsFreshEvidence(t *testing.T) {
	for _, name := range []string{"same watch status", "other watch status", "newly stale stream"} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			info := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).Return(nil, nil, nil, nil).Times(3)
			first := testProfilingCounter()
			second := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
			collector := newTestProfilingCollector(t, info, watcher, time.Second, second)
			collector.client = client
			t.Cleanup(collector.Cleanup)
			now := time.Unix(100, 0)
			collector.now = func() time.Time { return now }
			fields := []dcgm.Short{first.FieldID, second.FieldID}
			read := func(statusA, statusB int, timestampB int64) {
				client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
					profilingFieldValue(first.FieldID, statusA, 10, 0),
					profilingFieldValue(second.FieldID, statusB, timestampB, 0),
				}, nil)
			}
			read(dcgm.DCGM_ST_NOT_WATCHED, dcgm.DCGM_ST_OK, 10)
			client.EXPECT().UpdateAllFields().Return(nil)
			read(dcgm.DCGM_ST_NOT_SUPPORTED, dcgm.DCGM_ST_OK, 11)
			_, err := collector.GetMetrics()
			require.NoError(t, err)
			require.True(t, collector.profilingRepairPending)

			// Even explicit watch evidence waits for this operation's full window.
			now = now.Add(time.Second)
			read(dcgm.DCGM_ST_NOT_WATCHED, dcgm.DCGM_ST_OK, 12)
			_, err = collector.GetMetrics()
			require.NoError(t, err)
			now = now.Add(2 * time.Second)
			switch name {
			case "same watch status":
				read(dcgm.DCGM_ST_NOT_WATCHED, dcgm.DCGM_ST_OK, 13)
			case "other watch status":
				read(dcgm.DCGM_ST_NOT_SUPPORTED, dcgm.DCGM_ST_NOT_WATCHED, 13)
			case "newly stale stream":
				read(dcgm.DCGM_ST_NOT_SUPPORTED, dcgm.DCGM_ST_OK, 12)
			}
			client.EXPECT().UpdateAllFields().Return(nil)
			read(dcgm.DCGM_ST_OK, dcgm.DCGM_ST_OK, 20)
			got, err := collector.GetMetrics()
			require.NoError(t, err)
			assert.False(t, collector.profilingRepairPending)
			assert.Len(t, got[first], 1)
			assert.Len(t, got[second], 1)
		})
	}
}

// TestProfilingRepairRetainsOnlyFreshUnaffectedSamples keeps original native timestamps through retry blanks.
func TestProfilingRepairRetainsOnlyFreshUnaffectedSamples(t *testing.T) {
	for _, tt := range []struct {
		name    string
		delay   time.Duration
		missing bool
	}{
		{name: "fresh blank", delay: time.Second},
		{name: "fresh missing", delay: time.Second, missing: true},
		{name: "expired blank", delay: 2 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			delay := tt.delay
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			info := mockdeviceinfo.NewMockProvider(ctrl)
			info.EXPECT().InfoType().Return(dcgm.FE_NONE).AnyTimes()
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{MajorRange: []int{-1}}).AnyTimes()
			info.EXPECT().GPUCount().Return(uint(2)).AnyTimes()
			for gpu := uint(0); gpu < 2; gpu++ {
				info.EXPECT().GPU(gpu).Return(deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: gpu, UUID: fmt.Sprintf("GPU-%d", gpu)}}).AnyTimes()
			}
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).Return(nil, nil, nil, nil)
			counter := testProfilingCounter()
			collector := newTestProfilingCollector(t, info, watcher, time.Second)
			collector.client = client
			t.Cleanup(collector.Cleanup)
			now := time.Unix(100, 0)
			collector.now = func() time.Time { return now }
			fields := []dcgm.Short{counter.FieldID}
			client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
				profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
			}, nil)
			client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(1), fields).Return([]dcgm.FieldValue_v1{
				profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 7),
			}, nil)
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) ([]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error) {
				now = now.Add(delay)
				return nil, nil, nil, nil
			})
			client.EXPECT().UpdateAllFields().Return(nil)
			client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
				profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 0),
			}, nil)
			blank := profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 50, 0)
			binary.LittleEndian.PutUint64(blank.Value[:], uint64(dcgm.DCGM_FT_INT64_BLANK))
			rows := []dcgm.FieldValue_v1{blank}
			if tt.missing {
				rows = nil
			}
			client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(1), fields).Return(rows, nil)
			got, err := collector.GetMetrics()
			require.NoError(t, err)
			if delay < 2*time.Second {
				require.Len(t, got[counter], 2)
				assert.Equal(t, "GPU-1", got[counter][1].GPUUUID)
				assert.Equal(t, "7", got[counter][1].Value)
				assert.Equal(t, int64(10), got[counter][1].Timestamp)
			} else {
				require.Len(t, got[counter], 1, "expired original data must not be retained")
			}
			assert.Equal(t, int64(10), collector.profilingSamples[profilingSampleKey{dcgm.FE_GPU, 1, counter.FieldID}].timestamp)
		})
	}
}

// TestProfilingPartialBatchFailurePreservesEarlierValues limits watch repair to unread fields.
func TestProfilingPartialBatchFailurePreservesEarlierValues(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	info := testGPUDeviceInfo(ctrl)
	fields := make([]dcgm.Short, 129)
	for i := range fields {
		fields[i] = dcgm.Short(200 + i)
	}
	good := testProfilingCounter()
	bad := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
	temp := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	fields[0], fields[1], fields[len(fields)-1] = good.FieldID, temp.FieldID, bad.FieldID
	batches := devicewatchlistmanager.ReadFieldBatches(fields)
	require.Len(t, batches, 2)
	collector := &DCGMCollector{
		client: client, counters: []counters.Counter{good, bad, temp},
		deviceWatchList:       *devicewatchlistmanager.NewWatchList(info, fields, nil, devicewatcher.NewDeviceWatcher(), 1000),
		profilingStaleWindows: map[dcgm.Short]time.Duration{good.FieldID: time.Second, bad.FieldID: time.Second},
		profilingSamples:      make(map[profilingSampleKey]profilingSample),
	}
	client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), batches[0]).Return([]dcgm.FieldValue_v1{
		profilingFieldValue(good.FieldID, dcgm.DCGM_ST_OK, 10, 7), int64FieldValue(temp.FieldID, 42),
	}, nil)
	client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), batches[1]).Return(nil, &dcgm.Error{Code: dcgm.DCGM_ST_NOT_WATCHED})
	got, reason, err := collector.getMetricsOnce(nil)
	require.NoError(t, err)
	require.NotNil(t, reason)
	require.Len(t, got[good], 1)
	assert.Equal(t, "7", got[good][0].Value)
	assert.Equal(t, int64(10), got[good][0].Timestamp)
	assert.Len(t, got[temp], 1)
	assert.Empty(t, got[bad])
	require.Len(t, collector.profilingUnready, 1)
	assert.Contains(t, collector.profilingUnready, profilingSampleKey{dcgm.FE_GPU, 0, bad.FieldID})
}

// TestProfilingBlankWithoutRepairUsesOriginalFreshness covers native gaps during ordinary collection.
func TestProfilingBlankWithoutRepairUsesOriginalFreshness(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	info := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	watches := 0
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) ([]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error) {
		watches++
		return nil, nil, nil, nil
	}).Times(2)
	counter := testProfilingCounter()
	collector := newTestProfilingCollector(t, info, watcher, time.Second)
	collector.client = client
	t.Cleanup(collector.Cleanup)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	read := func(value dcgm.FieldValue_v1) {
		client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).Return([]dcgm.FieldValue_v1{value}, nil)
	}
	read(profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 7))
	got, err := collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	key := profilingSampleKey{dcgm.FE_GPU, 0, counter.FieldID}
	originalObservation := collector.profilingSamples[key].unchangedSince

	// Unavailable statuses and missing native timestamps keep their omission semantics.
	for _, value := range []dcgm.FieldValue_v1{
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_NOT_SUPPORTED, 50, 0),
		profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 0, 0),
	} {
		read(value)
		got, err = collector.GetMetrics()
		require.NoError(t, err)
		assert.Empty(t, got[counter])
	}

	now = now.Add(time.Second)
	blank := profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 50, 0)
	binary.LittleEndian.PutUint64(blank.Value[:], uint64(dcgm.DCGM_FT_INT64_BLANK))
	read(blank)
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	assert.Equal(t, "7", got[counter][0].Value)
	assert.Equal(t, int64(10), got[counter][0].Timestamp)
	assert.Equal(t, originalObservation, collector.profilingSamples[key].unchangedSince)
	assert.Equal(t, 1, watches, "a transient blank does not rearm a still-fresh stream")

	now = now.Add(500 * time.Millisecond)
	read(profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 11, 0))
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	assert.Equal(t, "0", got[counter][0].Value)
	assert.Equal(t, int64(11), got[counter][0].Timestamp)
	assert.Equal(t, now, collector.profilingSamples[key].unchangedSince)

	now = now.Add(time.Second)
	read(blank)
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 1)
	assert.Equal(t, int64(11), got[counter][0].Timestamp)
	assert.Equal(t, 1, watches)

	// Repeated blanks expire against the real sample, never against a fallback scrape.
	now = now.Add(time.Second)
	read(blank)
	client.EXPECT().UpdateAllFields().Return(nil)
	read(blank)
	got, err = collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got[counter])
	assert.True(t, collector.profilingRepairPending)
	assert.Equal(t, 2, watches)
	assert.Equal(t, int64(11), collector.profilingSamples[key].timestamp)
	collector.Cleanup()
	assert.Empty(t, collector.profilingSamples)
}

// TestPendingProfilingRepairKeepsEarlyEvidence waits for cooldown without losing another stream's fault.
func TestPendingProfilingRepairKeepsEarlyEvidence(t *testing.T) {
	for _, recovers := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovers=%t", recovers), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			info := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			watchCount := 3
			if recovers {
				watchCount = 2
			}
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).Return(nil, nil, nil, nil).Times(watchCount)
			first := testProfilingCounter()
			second := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
			fields := []dcgm.Short{first.FieldID, second.FieldID}
			list := *devicewatchlistmanager.NewWatchListWithGroups(info, fields, nil, []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{first.FieldID}, IntervalMSec: 1000},
				{Name: "fast", Fields: []dcgm.Short{second.FieldID}, IntervalMSec: 500},
			}, watcher, 1000)
			collector, err := newDCGMCollectorWithClient(client, []counters.Counter{first, second}, "host-a", &appconfig.Config{}, list)
			require.NoError(t, err)
			t.Cleanup(collector.Cleanup)
			now := time.Unix(100, 0)
			collector.now = func() time.Time { return now }
			read := func(a dcgm.FieldValue_v1, timestampB int64) {
				client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
					a, profilingFieldValue(second.FieldID, dcgm.DCGM_ST_OK, timestampB, 0),
				}, nil)
			}
			read(profilingFieldValue(first.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0), 10)
			client.EXPECT().UpdateAllFields().Return(nil)
			blank := profilingFieldValue(first.FieldID, dcgm.DCGM_ST_OK, 50, 0)
			binary.LittleEndian.PutUint64(blank.Value[:], uint64(dcgm.DCGM_FT_INT64_BLANK))
			read(blank, 10)
			_, err = collector.GetMetrics()
			require.NoError(t, err)

			// A regression blocks publication but must not consume a later stale signal.
			now = now.Add(500 * time.Millisecond)
			read(blank, 9)
			_, err = collector.GetMetrics()
			require.NoError(t, err)
			now = now.Add(500 * time.Millisecond)
			read(blank, 10)
			_, err = collector.GetMetrics()
			require.NoError(t, err)
			key := profilingSampleKey{dcgm.FE_GPU, 0, second.FieldID}
			assert.Contains(t, collector.profilingRepairEvidence, key)
			if recovers {
				now = now.Add(500 * time.Millisecond)
				read(blank, 11)
				_, err = collector.GetMetrics()
				require.NoError(t, err)
				assert.NotContains(t, collector.profilingRepairEvidence, key)
				now = now.Add(500 * time.Millisecond)
				read(blank, 11)
			} else {
				now = now.Add(time.Second)
				read(blank, 10)
				client.EXPECT().UpdateAllFields().Return(nil)
				read(profilingFieldValue(first.FieldID, dcgm.DCGM_ST_OK, 11, 0), 11)
			}
			got, err := collector.GetMetrics()
			require.NoError(t, err)
			assert.Equal(t, recovers, collector.profilingRepairPending)
			assert.Len(t, got[second], 1)
			assert.Empty(t, collector.profilingRepairEvidence)
		})
	}
}

// TestProfilingFailureFallbackKeepsOriginalExpiry bounds pre-rearm samples after slow nonfatal failures.
func TestProfilingFailureFallbackKeepsOriginalExpiry(t *testing.T) {
	for _, stage := range []string{"rearm", "retry"} {
		for _, delay := range []time.Duration{time.Second, 2 * time.Second} {
			t.Run(fmt.Sprintf("%s/%s", stage, delay), func(t *testing.T) {
				checkProfilingFallbackExpiry(t, stage, delay)
			})
		}
	}
}

// checkProfilingFallbackExpiry runs one slow failure and checks the original sample expiry.
func checkProfilingFallbackExpiry(t *testing.T, stage string, delay time.Duration) {
	t.Helper()

	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	info := testGPUDeviceInfo(ctrl)
	watcher := mockdevicewatcher.NewMockWatcher(ctrl)
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).Return(nil, nil, nil, nil)
	bad := testProfilingCounter()
	good := counters.Counter{FieldID: dcgm.DCGM_FI_PROF_SM_ACTIVE, FieldName: "DCGM_FI_PROF_SM_ACTIVE", PromType: "gauge"}
	temp := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	collector := newTestProfilingCollector(t, info, watcher, time.Second, good, temp)
	collector.client = client
	t.Cleanup(collector.Cleanup)
	now := time.Unix(100, 0)
	collector.now = func() time.Time { return now }
	fields := []dcgm.Short{bad.FieldID, good.FieldID, temp.FieldID}
	client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).Return([]dcgm.FieldValue_v1{
		profilingFieldValue(bad.FieldID, dcgm.DCGM_ST_NOT_WATCHED, 10, 0),
		profilingFieldValue(good.FieldID, dcgm.DCGM_ST_OK, 10, 7),
		int64FieldValue(temp.FieldID, 42),
	}, nil)
	watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).DoAndReturn(func([]devicewatcher.FieldWatchGroup, deviceinfo.Provider) ([]dcgm.GroupHandle, []dcgm.FieldHandle, []func(), error) {
		if stage == "rearm" {
			now = now.Add(delay)
			return nil, nil, nil, assert.AnError
		}
		return nil, nil, nil, nil
	})
	if stage == "retry" {
		client.EXPECT().UpdateAllFields().Return(nil)
		client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), fields).DoAndReturn(func(dcgm.Field_Entity_Group, uint, []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
			now = now.Add(delay)
			return nil, assert.AnError
		})
	}
	got, err := collector.GetMetrics()
	require.NoError(t, err)
	assert.Empty(t, got[bad])
	if delay < 2*time.Second {
		require.Len(t, got[good], 1)
		assert.Equal(t, "7", got[good][0].Value)
		assert.Equal(t, int64(10), got[good][0].Timestamp)
	} else {
		assert.Empty(t, got[good], "expired profiling must not survive a slow failure")
	}
	require.Len(t, got[temp], 1)
	assert.Equal(t, "42", got[temp][0].Value)
	assert.Equal(t, int64(100_000_000), got[temp][0].Timestamp)
}

// TestPartialMIGReadPreservesInheritedLabels keeps surviving GI/CI samples under their original label set.
func TestPartialMIGReadPreservesInheritedLabels(t *testing.T) {
	for _, group := range []dcgm.Field_Entity_Group{dcgm.FE_GPU_I, dcgm.FE_GPU_CI} {
		for _, mode := range []string{"cached parent", "partial parent cache", "read parent", "parent failure", "fatal parent failure"} {
			t.Run(fmt.Sprintf("%s/%s", group, mode), func(t *testing.T) {
				checkPartialMIGReadLabels(t, group, mode)
			})
		}
	}
}

// checkPartialMIGReadLabels checks label preservation for one MIG read and parent cache state.
func checkPartialMIGReadLabels(t *testing.T, group dcgm.Field_Entity_Group, mode string) {
	t.Helper()

	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	good := testProfilingCounter()
	badField := dcgm.Short(dcgm.DCGM_FI_PROF_SM_ACTIVE)
	label := counters.Counter{FieldID: dcgm.DCGM_FI_DEV_BOARD_SERIAL, FieldName: "DCGM_FI_DEV_BOARD_SERIAL", PromType: "label"}
	fields := make([]dcgm.Short, 129)
	for i := range fields {
		fields[i] = dcgm.Short(200 + i)
	}
	fields[0], fields[len(fields)-1] = good.FieldID, badField
	batches := devicewatchlistmanager.ReadFieldBatches(fields)
	require.Len(t, batches, 2)
	entity := devicemonitoring.Info{
		Entity:       dcgm.GroupEntityPair{EntityGroupId: group, EntityId: 7},
		DeviceInfo:   dcgm.Device{GPU: 0, UUID: "GPU-0"},
		InstanceInfo: &deviceinfo.GPUInstanceInfo{Info: dcgm.MigEntityInfo{NvmlInstanceId: 3}, ProfileName: "1g.test"},
	}
	if group == dcgm.FE_GPU_CI {
		entity.ComputeInstanceInfo = &deviceinfo.ComputeInstanceInfo{InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 2}, EntityId: 7}
	}
	collector := &DCGMCollector{
		client: client, counters: []counters.Counter{good, label}, inheritedLabelFields: []dcgm.Short{label.FieldID},
		profilingStaleWindows: map[dcgm.Short]time.Duration{good.FieldID: time.Second, badField: time.Second},
	}
	nativeErr := &dcgm.Error{Code: dcgm.DCGM_ST_NOT_WATCHED}
	client.EXPECT().EntityGetLatestValues(group, uint(7), batches[0]).Return([]dcgm.FieldValue_v1{
		profilingFieldValue(good.FieldID, dcgm.DCGM_ST_OK, 10, 7),
	}, nil)
	client.EXPECT().EntityGetLatestValues(group, uint(7), batches[1]).Return(nil, nativeErr)
	parent := []dcgm.FieldValue_v1{stringFieldValue(label.FieldID, "board-0")}
	parents := make(map[uint][]dcgm.FieldValue_v1)
	var labelErr error
	if mode == "cached parent" {
		parents[0] = parent
	} else {
		switch mode {
		case "partial parent cache":
			parents[0] = []dcgm.FieldValue_v1{int64FieldValue(dcgm.DCGM_FI_DEV_GPU_TEMP, 42)}
		case "parent failure":
			labelErr = assert.AnError
			parent = nil
		case "fatal parent failure":
			labelErr = &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
			parent = nil
		}
		client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{label.FieldID}).Return(parent, labelErr)
	}
	values, err := collector.valuesForRead(devicewatchlistmanager.ReadRequest{Entity: entity, NativeEntity: entity.Entity, Fields: fields, Layout: &devicewatchlistmanager.ReadLayout{Batches: batches}}, parents)
	require.ErrorIs(t, err, nativeErr, "partial status must survive successful or failed inheritance")
	metrics := make(MetricsByCounter)
	collector.toMetric(metrics, values, entity, 100, nil)
	if labelErr != nil {
		require.ErrorIs(t, err, labelErr)
		assert.Empty(t, values)
		assert.Empty(t, metrics, "missing inherited labels must never change a surviving metric's label set")
		if mode == "fatal parent failure" {
			assert.True(t, dcgmerrors.IsFatalScrapeError(err))
			assert.Nil(t, collector.repairReasonForError(err))
		}
		return
	}
	require.Len(t, metrics[good], 1)
	assert.Equal(t, "board-0", metrics[good][0].Labels[label.FieldName])
	assert.Equal(t, "3", metrics[good][0].GPUInstanceID)
	assert.Equal(t, int64(10), metrics[good][0].Timestamp)
	if group == dcgm.FE_GPU_CI {
		assert.Equal(t, "2", metrics[good][0].GPUComputeInstanceID)
	}
}

// TestNonfiniteProfilingFallbackUsesOriginalFreshness bounds successful invalid readings by the last real sample.
func TestNonfiniteProfilingFallbackUsesOriginalFreshness(t *testing.T) {
	for _, test := range []struct {
		name  string
		value float64
	}{
		{name: "NaN", value: math.NaN()},
		{name: "positive infinity", value: math.Inf(1)},
		{name: "negative infinity", value: math.Inf(-1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			info := testGPUDeviceInfo(ctrl)
			watcher := mockdevicewatcher.NewMockWatcher(ctrl)
			watcher.EXPECT().WatchDeviceFieldGroups(gomock.Any(), info).Return(nil, nil, nil, nil).Times(2)
			counter := testProfilingCounter()
			collector := newTestProfilingCollector(t, info, watcher, time.Second)
			collector.client = client
			t.Cleanup(collector.Cleanup)
			now := time.Unix(100, 0)
			collector.now = func() time.Time { return now }
			read := func(value dcgm.FieldValue_v1) {
				client.EXPECT().EntityGetLatestValues(dcgm.FE_GPU, uint(0), []dcgm.Short{counter.FieldID}).Return([]dcgm.FieldValue_v1{value}, nil)
			}
			valid := profilingFieldValue(counter.FieldID, dcgm.DCGM_ST_OK, 10, 0)
			valid.FieldType = dcgm.DCGM_FT_DOUBLE
			binary.LittleEndian.PutUint64(valid.Value[:], math.Float64bits(7))
			read(valid)
			_, err := collector.GetMetrics()
			require.NoError(t, err)
			key := profilingSampleKey{dcgm.FE_GPU, 0, counter.FieldID}
			originalObservation := collector.profilingSamples[key].unchangedSince
			invalid := valid
			invalid.TS = 50
			binary.LittleEndian.PutUint64(invalid.Value[:], math.Float64bits(test.value))

			// A successful invalid value can fall back, but explicit errors or absent native time cannot.
			unavailable := invalid
			unavailable.Status = dcgm.DCGM_ST_NOT_SUPPORTED
			untimestamped := invalid
			untimestamped.TS = 0
			for _, value := range []dcgm.FieldValue_v1{unavailable, untimestamped} {
				read(value)
				got, err := collector.GetMetrics()
				require.NoError(t, err)
				assert.Empty(t, got[counter])
			}
			for _, advance := range []time.Duration{time.Second, 500 * time.Millisecond} {
				now = now.Add(advance)
				read(invalid)
				got, err := collector.GetMetrics()
				require.NoError(t, err)
				require.Len(t, got[counter], 1)
				assert.Equal(t, "7.000000", got[counter][0].Value)
				assert.Equal(t, int64(10), got[counter][0].Timestamp)
				assert.Equal(t, "GPU-0", got[counter][0].GPUUUID)
				assert.Equal(t, originalObservation, collector.profilingSamples[key].unchangedSince)
				assert.False(t, collector.profilingRepairPending)
			}

			now = now.Add(500 * time.Millisecond)
			read(invalid)
			client.EXPECT().UpdateAllFields().Return(nil)
			read(invalid)
			got, err := collector.GetMetrics()
			require.NoError(t, err)
			assert.Empty(t, got[counter], "repeated invalid readings must expire against the original real observation")
			assert.True(t, collector.profilingRepairPending)
			assert.Equal(t, int64(10), collector.profilingSamples[key].timestamp)
			assert.Equal(t, originalObservation, collector.profilingSamples[key].unchangedSince)
		})
	}
}
