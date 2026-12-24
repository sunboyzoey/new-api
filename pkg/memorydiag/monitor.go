// Package memorydiag records bounded, local evidence before memory exhaustion.
// Profiles contain allocation stacks, never raw heap contents or request bodies.
package memorydiag

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	profileLimit     = 16 << 20
	stackLimit       = 8 << 20
	metadataLimit    = 2 << 20
	timelineLimit    = 5 << 20
	retainedCaptures = 8
)

type sample struct {
	At             time.Time `json:"at"`
	RSSBytes       uint64    `json:"rss_bytes"`
	HeapAlloc      uint64    `json:"heap_alloc"`
	HeapInuse      uint64    `json:"heap_inuse"`
	HeapSys        uint64    `json:"heap_sys"`
	HeapReleased   uint64    `json:"heap_released"`
	StackInuse     uint64    `json:"stack_inuse"`
	TotalAlloc     uint64    `json:"total_alloc"`
	NumGC          uint32    `json:"num_gc"`
	GCCPUFraction  float64   `json:"gc_cpu_fraction"`
	Goroutines     int       `json:"goroutines"`
	ActiveRequests int64     `json:"active_requests"`
}

type monitor struct {
	dir        string
	thresholds []uint64
	snapshot   func() any
	active     func() int64
	// Levels only advance after a successful capture. Each process records one
	// baseline plus at most one capture per threshold, even if memory oscillates.
	level       int
	lastCapture time.Time
}

var startOnce sync.Once

// Start does not expose a profiling HTTP endpoint, change GC settings, or force
// a collection under pressure. All files remain private to the service account.
func Start(ctx context.Context, snapshot func() any, active func() int64) {
	startOnce.Do(func() {
		if !common.GetEnvOrDefaultBool("MEMORY_DIAGNOSTICS_ENABLED", true) {
			return
		}
		dir := os.Getenv("MEMORY_DIAGNOSTICS_DIR")
		if dir == "" {
			dir = filepath.Join("data", "memory-diagnostics")
		}
		m := &monitor{dir: dir, thresholds: []uint64{2 << 30, 4 << 30, 8 << 30, 12 << 30, 16 << 30, 20 << 30}, snapshot: snapshot, active: active, level: -1}
		if err := os.MkdirAll(dir, 0700); err != nil {
			common.SysError("memory diagnostics directory unavailable: " + err.Error())
			return
		}
		common.SysLog("automatic memory diagnostics enabled: " + dir)
		go m.serve(ctx)
	})
}

func (m *monitor) serve(ctx context.Context) {
	defer func() {
		if recover() != nil {
			common.SysError("memory diagnostics stopped unexpectedly")
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastLogged time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			current := sample{
				At: now.UTC(), RSSBytes: residentBytes(),
				HeapAlloc: stats.HeapAlloc, HeapInuse: stats.HeapInuse,
				HeapSys: stats.HeapSys, HeapReleased: stats.HeapReleased,
				StackInuse: stats.StackInuse, TotalAlloc: stats.TotalAlloc,
				NumGC: stats.NumGC, GCCPUFraction: stats.GCCPUFraction,
				Goroutines: runtime.NumGoroutine(),
			}
			if m.active != nil {
				current.ActiveRequests = m.active()
			}
			if now.Sub(lastLogged) >= 10*time.Second {
				if err := m.appendTimeline(current); err != nil {
					common.SysError("memory diagnostics timeline unavailable: " + err.Error())
				}
				lastLogged = now
			}
			level := m.captureLevel(current, now)
			if level < 0 {
				continue
			}
			m.lastCapture = now // Failed captures also back off, so a full disk cannot loop.
			if err := m.capture(current, stats, level); err != nil {
				common.SysError("memory diagnostics capture failed: " + err.Error())
				continue
			}
			m.level = level
		}
	}
}

func (m *monitor) captureLevel(current sample, now time.Time) int {
	if !m.lastCapture.IsZero() && now.Sub(m.lastCapture) < 10*time.Second {
		return -1
	}
	level := 0
	for i, threshold := range m.thresholds {
		if max(current.RSSBytes, current.HeapAlloc) >= threshold {
			level = i + 1
		}
	}
	if level <= m.level {
		return -1
	}
	return level
}

func residentBytes() uint64 {
	// Linux RSS includes Go heap, stacks, native allocations and resident mappings.
	data, err := os.ReadFile("/proc/self/statm")
	// HeapAlloc still triggers capture on other platforms.
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}

func (m *monitor) appendTimeline(current sample) error {
	path := filepath.Join(m.dir, "timeline.jsonl")
	info, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && info.Size() >= timelineLimit {
		if err := os.Remove(path + ".2"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(path+".1", path+".2"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	data, err := common.Marshal(current)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	return errors.Join(writeErr, closeErr)
}

func (m *monitor) capture(current sample, stats runtime.MemStats, level int) error {
	if err := m.prune(); err != nil {
		return err
	}
	name := fmt.Sprintf("capture-%s-p%d-l%d", current.At.Format("20060102T150405.000000000Z"), os.Getpid(), level)
	dir := filepath.Join(m.dir, name)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	metadata := map[string]any{
		"body_cache": common.GetDiskCacheStats(),
		"status":     "capturing", "sample": current, "runtime": stats,
		"version": common.Version, "pid": os.Getpid(),
		"go_version": runtime.Version(), "level": level,
		"profile_errors": map[string]string{},
		"note":           "Sampled Go allocation and goroutine stacks; no forced GC. Heap in-use samples can lag by up to two GC cycles. Request content, headers, query strings and credentials are excluded.",
	}
	if m.snapshot != nil {
		metadata["requests"] = m.snapshot()
	}
	if err := writeMetadata(filepath.Join(dir, "metadata.json"), metadata); err != nil {
		return err
	}
	common.SysLog(fmt.Sprintf("memory diagnostics capture started: %s rss=%d heap=%d active=%d", dir, current.RSSBytes, current.HeapAlloc, current.ActiveRequests))
	profileErrors := metadata["profile_errors"].(map[string]string)
	for _, profile := range []struct {
		name, file string
		limit      int64
	}{{"heap", "heap.pprof", profileLimit}, {"goroutine", "goroutine.pprof", stackLimit}} {
		err := writeProfile(filepath.Join(dir, profile.file), profile.name, profile.limit)
		if err != nil {
			profileErrors[profile.name] = err.Error()
		}
	}
	metadata["status"] = "complete"
	if len(profileErrors) > 0 {
		metadata["status"] = "partial"
	}
	if err := writeMetadata(filepath.Join(dir, "metadata.json"), metadata); err != nil {
		return err
	}
	if len(profileErrors) > 0 {
		return fmt.Errorf("profiles incomplete in %s", dir)
	}
	common.SysLog("memory diagnostics capture saved: " + dir)
	return nil
}

func (m *monitor) prune() error {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return err
	}
	names := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "capture-") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names[:max(0, len(names)-retainedCaptures+1)] {
		if err := os.RemoveAll(filepath.Join(m.dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func writeMetadata(path string, value any) error {
	data, err := common.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > metadataLimit {
		return errors.New("diagnostics metadata exceeds limit")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".metadata-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

type boundedWriter struct {
	writer    io.Writer
	remaining int64
}

func (w *boundedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, errors.New("diagnostic profile exceeds limit")
	}
	n, err := w.writer.Write(data)
	w.remaining -= int64(n)
	return n, err
}

func writeProfile(path, name string, limit int64) error {
	profile := pprof.Lookup(name)
	if profile == nil {
		return fmt.Errorf("profile unavailable: %s", name)
	}
	file, err := os.OpenFile(path+".partial", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(path + ".partial")
	writeErr := profile.WriteTo(&boundedWriter{writer: file, remaining: limit}, 0)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(path+".partial", path)
}
