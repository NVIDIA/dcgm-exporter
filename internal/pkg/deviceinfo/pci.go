/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package deviceinfo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HasNVIDIAPCI checks the kernel's PCI vendor files without initializing NVML.
func HasNVIDIAPCI(root string) (bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, fmt.Errorf("read PCI devices: %w", err)
	}
	for _, entry := range entries {
		vendor, err := os.ReadFile(filepath.Join(root, entry.Name(), "vendor"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read PCI vendor: %w", err)
		}
		if strings.TrimSpace(string(vendor)) == "0x10de" {
			return true, nil
		}
	}
	return false, nil
}
