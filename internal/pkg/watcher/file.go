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

package watcher

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// FileWatcher monitors a file for changes using fsnotify.
type FileWatcher struct {
	filePath            string
	debounceDelay       time.Duration
	eventMask           fsnotify.Op
	initialInfo         os.FileInfo
	initialInfoProvided bool
}

// FileWatcherOption configures a FileWatcher.
type FileWatcherOption func(*FileWatcher)

// WithInitialFileInfo checks for changes since a caller's earlier file snapshot.
// A nil snapshot means the file was missing; omitting this option skips the check.
func WithInitialFileInfo(info os.FileInfo) FileWatcherOption {
	return func(fw *FileWatcher) {
		fw.initialInfo = info
		fw.initialInfoProvided = true
	}
}

// WithDebounceDelay sets the debounce delay for file change events.
// Default is 200ms.
func WithDebounceDelay(delay time.Duration) FileWatcherOption {
	return func(fw *FileWatcher) {
		fw.debounceDelay = delay
	}
}

// WithEventMask sets which filesystem events to watch for.
// Default is Create|Write|Remove|Rename.
func WithEventMask(mask fsnotify.Op) FileWatcherOption {
	return func(fw *FileWatcher) {
		fw.eventMask = mask
	}
}

// NewFileWatcher creates a new file watcher for the specified file path.
// Accepts optional configuration via FileWatcherOption functions.
func NewFileWatcher(filePath string, opts ...FileWatcherOption) *FileWatcher {
	fw := &FileWatcher{
		filePath:      filePath,
		debounceDelay: 200 * time.Millisecond,
		eventMask:     fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename,
	}

	for _, opt := range opts {
		opt(fw)
	}

	return fw
}

// Watch monitors the file and calls onChange after a debounced modification.
// It returns the context error on cancellation. Setup failures and a closed
// fsnotify channel also return an error; fsnotify errors are logged and
// watching continues.
func (fw *FileWatcher) Watch(ctx context.Context, onChange func()) error {
	slog.Info("Watching for changes in file",
		slog.String("file", fw.filePath),
		slog.Duration("debounce", fw.debounceDelay))

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("failed to create file watcher: %w", err)
	}
	defer watcher.Close()

	dir := filepath.Dir(fw.filePath)

	err = watcher.Add(dir)
	if err != nil {
		return fmt.Errorf("failed to watch directory %s: %w", dir, err)
	}

	// Register before comparing snapshots so later changes stay queued by fsnotify.
	// Callers without a snapshot retain the current file as their initial state.
	lastInfo := fw.reconcileInitialFileInfo(ctx, onChange)
	return fw.watchEvents(ctx, watcher, lastInfo, onChange)
}

// reconcileInitialFileInfo seeds current metadata and reports a changed caller snapshot.
// The filesystem watch must already be registered before this method is called.
func (fw *FileWatcher) reconcileInitialFileInfo(ctx context.Context, onChange func()) os.FileInfo {
	var lastInfo os.FileInfo
	info, statErr := os.Stat(filepath.Join(filepath.Dir(fw.filePath), filepath.Base(fw.filePath)))
	if statErr == nil {
		lastInfo = info
		slog.Debug("Initialized file watcher with current timestamp",
			slog.String("file", fw.filePath),
			slog.Time("initial_modtime", info.ModTime()))
	}
	if fw.initialInfoProvided && (statErr == nil || os.IsNotExist(statErr)) && ctx.Err() == nil {
		if fileInfoChanged(fw.initialInfo, lastInfo) {
			onChange()
		}
	}
	return lastInfo
}

// fileInfoChanged compares file presence, identity, and modification time.
func fileInfoChanged(previous, current os.FileInfo) bool {
	if previous == nil || current == nil {
		return (previous == nil) != (current == nil)
	}
	return !os.SameFile(previous, current) || previous.ModTime() != current.ModTime()
}

// watchEvents debounces changes until cancellation or a filesystem channel closes.
// The caller owns and closes the registered watcher after this loop returns.
func (fw *FileWatcher) watchEvents(ctx context.Context, watcher *fsnotify.Watcher, lastInfo os.FileInfo, onChange func()) error {
	filePath := filepath.Join(filepath.Dir(fw.filePath), filepath.Base(fw.filePath))
	var (
		debounceTimer *time.Timer
		timerCh       <-chan time.Time
	)

	for {
		select {
		case <-ctx.Done():
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			slog.Debug("File watcher stopping", slog.String("file", fw.filePath))
			return ctx.Err()

		case <-timerCh:
			// Debounce timer expired, check if file was actually modified
			info, err := os.Stat(filePath)
			if (err == nil || os.IsNotExist(err)) && fileInfoChanged(lastInfo, info) {
				lastInfo = info
				onChange()
			}
			timerCh = nil

		case event, ok := <-watcher.Events:
			if !ok {
				return fmt.Errorf("watcher events channel closed")
			}

			if fw.matchesFileEvent(event) {
				debounceTimer = resetDebounceTimer(debounceTimer, fw.debounceDelay)
				timerCh = debounceTimer.C
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return fmt.Errorf("watcher errors channel closed")
			}
			slog.Warn("File watcher error",
				slog.String("file", fw.filePath),
				slog.String("error", err.Error()))
		}
	}
}

// matchesFileEvent includes the selected file and projected-volume symlink updates.
func (fw *FileWatcher) matchesFileEvent(event fsnotify.Event) bool {
	eventFile := filepath.Base(event.Name)
	return event.Op&fw.eventMask != 0 && (eventFile == filepath.Base(fw.filePath) || eventFile == "..data")
}

// resetDebounceTimer creates a timer or drains its old expiry before resetting it.
func resetDebounceTimer(timer *time.Timer, delay time.Duration) *time.Timer {
	if timer == nil {
		return time.NewTimer(delay)
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
	return timer
}
