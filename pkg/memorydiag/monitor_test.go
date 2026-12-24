package memorydiag

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryDiagnosticThresholds(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name      string
		level     int
		rss, heap uint64
		last      time.Time
		want      int
	}{
		{name: "baseline", level: -1, want: 0},
		{name: "no duplicate baseline", level: 0, want: -1},
		{name: "RSS threshold", level: 0, rss: 2 << 30, want: 1},
		{name: "heap fallback", level: 0, heap: 4 << 30, want: 2},
		{name: "recovery does not repeat", level: 3, rss: 2 << 30, want: -1},
		{name: "rate limit profile work", level: 0, rss: 20 << 30, last: now.Add(-9 * time.Second), want: -1},
		{name: "skip crossed levels", level: 0, rss: 20 << 30, last: now.Add(-10 * time.Second), want: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := monitor{thresholds: []uint64{2 << 30, 4 << 30, 8 << 30, 12 << 30, 16 << 30, 20 << 30}, level: tc.level, lastCapture: tc.last}
			assert.Equal(t, tc.want, m.captureLevel(sample{RSSBytes: tc.rss, HeapAlloc: tc.heap}, now))
		})
	}
}

func TestMemoryDiagnosticEvidence(t *testing.T) {
	m := monitor{dir: t.TempDir(), snapshot: func() any { return map[string]int{"active": 3} }}
	// Old captures are bounded across process restarts; unrelated directories stay.
	for i := range 8 {
		require.NoError(t, os.Mkdir(filepath.Join(m.dir, fmt.Sprintf("capture-2000010%d", i)), 0700))
	}
	require.NoError(t, os.Mkdir(filepath.Join(m.dir, "operator-files"), 0700))
	current := sample{At: time.Unix(1700000000, 0).UTC(), RSSBytes: 4 << 30, ActiveRequests: 3}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	require.NoError(t, m.capture(current, stats, 2))
	dirs, err := filepath.Glob(filepath.Join(m.dir, "capture-*"))
	require.NoError(t, err)
	require.Len(t, dirs, 8)
	_, err = os.Stat(filepath.Join(m.dir, "capture-20000100"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(m.dir, "operator-files"))
	require.NoError(t, err)
	dir := dirs[len(dirs)-1]
	metadata, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	require.NoError(t, err)
	var saved map[string]any
	require.NoError(t, common.Unmarshal(metadata, &saved))
	assert.Equal(t, float64(3), saved["requests"].(map[string]any)["active"])
	assert.Empty(t, saved["profile_errors"])
	assert.Equal(t, "complete", saved["status"])
	for _, artifact := range []struct{ file, kind string }{{"heap.pprof", "inuse_space"}, {"goroutine.pprof", "goroutine"}} {
		output, err := exec.Command("go", "tool", "pprof", "-top", filepath.Join(dir, artifact.file)).CombinedOutput()
		require.NoError(t, err, string(output))
		assert.Contains(t, string(output), "Type: "+artifact.kind)
		info, err := os.Stat(filepath.Join(dir, artifact.file))
		require.NoError(t, err)
		assert.Zero(t, info.Mode().Perm()&0077)
	}
	require.Error(t, writeProfile(filepath.Join(dir, "limited.pprof"), "heap", 1))
	_, err = os.Stat(filepath.Join(dir, "limited.pprof"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a truncated profile must not look complete")
	_, err = os.Stat(filepath.Join(dir, "limited.pprof.partial"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, writeMetadata(filepath.Join(dir, "metadata.json"), map[string]string{"status": "complete"}))
	require.Error(t, writeMetadata(filepath.Join(dir, "metadata.json"), strings.Repeat("x", metadataLimit+1)))
	data, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"status":"complete"}`, string(data), "failed updates preserve earlier evidence")
}

func TestMemoryDiagnosticTimelineRotation(t *testing.T) {
	m := monitor{dir: t.TempDir()}
	path := filepath.Join(m.dir, "timeline.jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(timelineLimit))
	require.NoError(t, file.Close())
	require.NoError(t, os.WriteFile(path+".1", []byte("previous"), 0600))
	require.NoError(t, os.WriteFile(path+".2", []byte("expired"), 0600))
	require.NoError(t, m.appendTimeline(sample{RSSBytes: 123, ActiveRequests: 9}))
	old, err := os.ReadFile(path + ".2")
	require.NoError(t, err)
	assert.Equal(t, "previous", string(old))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var current sample
	require.NoError(t, common.Unmarshal(data, &current))
	assert.Equal(t, uint64(123), current.RSSBytes)
	assert.Equal(t, int64(9), current.ActiveRequests)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
}

func TestMemoryDiagnosticRequestAttributionAndPrivacy(t *testing.T) {
	engine := gin.New()
	engine.Use(middleware.StatsMiddleware())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); <-done })
	engine.POST("/v1/test/:name", func(c *gin.Context) {
		c.Set(common.RequestIdKey, "diagnostic-fixture")
		common.SetContextKey(c, constant.ContextKeyUserId, 1640)
		common.SetContextKey(c, constant.ContextKeyChannelId, 131)
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-fixture")
		close(entered)
		<-release
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/test/path-secret?key=query-secret", strings.NewReader("body-secret"))
	req.Header.Set("Authorization", "Bearer header-secret")
	response := httptest.NewRecorder()
	go func() { defer close(done); engine.ServeHTTP(response, req) }()
	<-entered
	snapshot := middleware.GetMemoryDiagnosticStats().(middleware.DiagnosticRequestStats)
	assert.Equal(t, int64(1), snapshot.Active)
	require.Len(t, snapshot.Oldest, 1)
	assert.Equal(t, 1640, snapshot.Oldest[0].UserID)
	assert.Equal(t, 131, snapshot.Oldest[0].ChannelID)
	assert.Equal(t, "gpt-fixture", snapshot.Oldest[0].Model)
	assert.Equal(t, int64(len("body-secret")), snapshot.Oldest[0].BodyBytes)
	assert.Equal(t, "/v1/test/:name", snapshot.Oldest[0].Route)
	require.Len(t, snapshot.ByUser, 1)
	assert.Equal(t, "1640", snapshot.ByUser[0].Key)
	data, err := common.Marshal(snapshot)
	require.NoError(t, err)
	for _, secret := range []string{"body-secret", "header-secret", "query-secret", "path-secret"} {
		assert.NotContains(t, string(data), secret)
	}
	releaseOnce.Do(func() { close(release) })
	<-done
	assert.Equal(t, http.StatusNoContent, response.Code)
	snapshot = middleware.GetMemoryDiagnosticStats().(middleware.DiagnosticRequestStats)
	assert.Zero(t, snapshot.Active)
	assert.Zero(t, snapshot.Tracked)
	assert.Empty(t, snapshot.Oldest)
}
