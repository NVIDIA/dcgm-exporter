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

package nvmlinjection

import (
	"bytes"
	"fmt"
	"os"
	"strconv"

	"gopkg.in/yaml.v3"
)

// nvmlFixture is a parsed NVML injection fixture. It keeps the YAML node tree
// so values it does not change are written back exactly as read.
type nvmlFixture struct {
	path        string
	document    yaml.Node
	devices     *yaml.Node
	deviceOrder *yaml.Node
	count       *yaml.Node
}

// MergeFixtures writes to out one NVML injection fixture holding the GPUs of
// base followed by the GPUs of each extra fixture, in DeviceOrder order. Host
// tests use it to build a node of more than one GPU model from DCGM's
// single-model SKU fixtures. Added GPUs get the next Index and MinorNumber,
// and Global.DeviceOrder and Global.Count list every GPU. The other Global
// values are base's. Each fixture must list its GPUs as a sequence of UUIDs in
// Global.DeviceOrder, each with a Device entry holding PciInfo.ReturnValue.busId.
// It fails when two GPUs share a UUID or a PCI bus ID.
func MergeFixtures(out, base string, extras ...string) error {
	merged, err := readNVMLFixture(base)
	if err != nil {
		return err
	}

	busIDs, err := merged.busIDs()
	if err != nil {
		return err
	}

	for _, path := range extras {
		extra, err := readNVMLFixture(path)
		if err != nil {
			return err
		}

		if err := merged.addDevices(extra, busIDs); err != nil {
			return err
		}
	}

	merged.count.Value = strconv.Itoa(len(merged.deviceOrder.Content))
	merged.count.Tag = "!!int"
	return merged.write(out)
}

// readNVMLFixture parses the fixture at path and finds the parts a merge
// changes. The file must be one YAML document whose top-level mapping has a
// Device mapping keyed by GPU UUID and a Global mapping with DeviceOrder, a
// sequence of UUID strings, and Count.ReturnValue.
func readNVMLFixture(path string) (*nvmlFixture, error) {
	contents, err := os.ReadFile(path) // #nosec G304 -- the path is a fixture file the calling test chose.
	if err != nil {
		return nil, fmt.Errorf("read NVML injection fixture: %w", err)
	}

	fixture := &nvmlFixture{path: path}
	if err := yaml.Unmarshal(contents, &fixture.document); err != nil {
		return nil, fmt.Errorf("parse NVML injection fixture %s: %w", path, err)
	}

	if len(fixture.document.Content) != 1 {
		return nil, fmt.Errorf("NVML injection fixture %s holds no YAML document", path)
	}

	root := fixture.document.Content[0]
	fixture.devices, err = mappingValue(root, path, "Device")
	if err != nil {
		return nil, err
	}

	if fixture.devices.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("NVML injection fixture %s: Device must be a mapping of GPU UUIDs", path)
	}

	global, err := mappingValue(root, path, "Global")
	if err != nil {
		return nil, err
	}

	fixture.deviceOrder, err = mappingValue(global, path, "DeviceOrder")
	if err != nil {
		return nil, err
	}

	if err := checkDeviceOrder(fixture.deviceOrder, path); err != nil {
		return nil, err
	}

	fixture.count, err = mappingValue(global, path, "Count", "ReturnValue")

	return fixture, err
}

// checkDeviceOrder returns an error unless order, the Global.DeviceOrder node
// of the fixture at path, is a sequence of non-empty UUID strings. A null or
// scalar DeviceOrder would otherwise merge no GPUs without saying so.
func checkDeviceOrder(order *yaml.Node, path string) error {
	if order.Kind != yaml.SequenceNode {
		return fmt.Errorf("NVML injection fixture %s: Global.DeviceOrder must be a list of GPU UUIDs", path)
	}

	for i, uuid := range order.Content {
		if uuid.Kind != yaml.ScalarNode || uuid.Value == "" {
			return fmt.Errorf("NVML injection fixture %s: Global.DeviceOrder entry %d must be a GPU UUID", path, i)
		}
	}

	return nil
}

// busIDs maps the PCI bus ID of each GPU in the fixture's DeviceOrder to the
// GPU's UUID. It fails when a listed GPU has no Device entry or bus ID, or when
// two GPUs of the fixture share a bus ID.
func (f *nvmlFixture) busIDs() (map[string]string, error) {
	busIDs := map[string]string{}
	for _, uuid := range f.deviceOrder.Content {
		_, busID, err := f.device(uuid.Value)
		if err != nil {
			return nil, err
		}

		if other, clash := busIDs[busID]; clash {
			return nil, fmt.Errorf("GPUs %s and %s of %s share PCI bus ID %s", other, uuid.Value, f.path, busID)
		}

		busIDs[busID] = uuid.Value
	}
	return busIDs, nil
}

// device returns the Device entry of the GPU with uuid and its PCI bus ID,
// read from PciInfo.ReturnValue.busId. It fails when either is missing.
func (f *nvmlFixture) device(uuid string) (*yaml.Node, string, error) {
	device, err := mappingValue(f.devices, f.path, uuid)
	if err != nil {
		return nil, "", err
	}

	busID, err := mappingValue(device, f.path, "PciInfo", "ReturnValue", "busId")
	if err != nil {
		return nil, "", fmt.Errorf("GPU %s: %w", uuid, err)
	}

	return device, busID.Value, nil
}

// addDevices appends every GPU in extra's DeviceOrder to f, renumbering its
// Index.ReturnValue and MinorNumber.ReturnValue to its new position. busIDs
// maps the bus IDs already in f to their UUIDs and gains the new ones. It
// fails on a UUID or bus ID that f already holds.
func (f *nvmlFixture) addDevices(extra *nvmlFixture, busIDs map[string]string) error {
	for _, uuid := range extra.deviceOrder.Content {
		if _, err := mappingValue(f.devices, f.path, uuid.Value); err == nil {
			return fmt.Errorf("NVML injection fixtures %s and %s both hold GPU %s", f.path, extra.path, uuid.Value)
		}

		device, busID, err := extra.device(uuid.Value)
		if err != nil {
			return err
		}

		if other, clash := busIDs[busID]; clash {
			return fmt.Errorf("GPU %s of %s has PCI bus ID %s, which GPU %s already has", uuid.Value, extra.path, busID, other)
		}

		position := strconv.Itoa(len(f.deviceOrder.Content))
		for _, key := range []string{"Index", "MinorNumber"} {
			value, err := mappingValue(device, extra.path, key, "ReturnValue")
			if err != nil {
				return fmt.Errorf("GPU %s: %w", uuid.Value, err)
			}

			value.Value, value.Tag = position, "!!int"
		}

		f.devices.Content = append(f.devices.Content, uuid, device)
		f.deviceOrder.Content = append(f.deviceOrder.Content, uuid)
		busIDs[busID] = uuid.Value
	}
	return nil
}

// write encodes the fixture's YAML tree with two-space indentation and saves
// it to path with mode 0600, replacing any file there.
func (f *nvmlFixture) write(path string) error {
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(&f.document); err != nil {
		return fmt.Errorf("encode merged NVML injection fixture: %w", err)
	}

	if err := encoder.Close(); err != nil {
		return fmt.Errorf("encode merged NVML injection fixture: %w", err)
	}

	if err := os.WriteFile(path, buffer.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write merged NVML injection fixture: %w", err)
	}

	return nil
}

// mappingValue follows keys from node through nested YAML mappings and
// returns the value node of the last key. node must be a mapping node; path
// is the fixture file, used only in the error, which names the keys up to the
// missing one.
func mappingValue(node *yaml.Node, path string, keys ...string) (*yaml.Node, error) {
	current := node
	for depth, key := range keys {
		next := lookupKey(current, key)
		if next == nil {
			return nil, fmt.Errorf("NVML injection fixture %s has no %v", path, keys[:depth+1])
		}

		current = next
	}
	return current, nil
}

// lookupKey returns the value node of key in node, a YAML mapping node whose
// Content alternates key and value nodes. It returns nil when node is not a
// mapping or has no such key.
func lookupKey(node *yaml.Node, key string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
