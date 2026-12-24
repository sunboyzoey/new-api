package middleware

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

// HTTPStats 存储HTTP统计信息
type HTTPStats struct {
	activeConnections int64
}

var globalStats = &HTTPStats{}

// StatsMiddleware 统计中间件
func StatsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 增加活跃连接数
		atomic.AddInt64(&globalStats.activeConnections, 1)

		diagnosticRequests.Lock()
		if len(diagnosticRequests.active) < maxDiagnosticRequests {
			diagnosticRequests.active[c] = diagnosticRequest{context: c, started: time.Now(), route: c.FullPath(), method: c.Request.Method, declaredBytes: c.Request.ContentLength}
		}
		diagnosticRequests.Unlock()

		// 确保在请求结束时减少连接数
		defer func() {
			diagnosticRequests.Lock()
			delete(diagnosticRequests.active, c)
			diagnosticRequests.Unlock()
			atomic.AddInt64(&globalStats.activeConnections, -1)
		}()

		c.Next()
	}
}

// StatsInfo 统计信息结构
type StatsInfo struct {
	ActiveConnections int64 `json:"active_connections"`
}

// GetStats 获取统计信息
func GetStats() StatsInfo {
	return StatsInfo{
		ActiveConnections: atomic.LoadInt64(&globalStats.activeConnections),
	}
}

// Diagnostic request tracking keeps only a bounded set of active Gin contexts.
// Snapshots read selected keys through Gin's synchronized Get API, while the
// registry lock prevents a finished context being returned to Gin's pool.
const maxDiagnosticRequests = 10000

type diagnosticRequest struct {
	context       *gin.Context
	started       time.Time
	route         string
	method        string
	declaredBytes int64
}

type DiagnosticRequest struct {
	RequestID string `json:"request_id"`
	UserID    int    `json:"user_id"`
	ChannelID int    `json:"channel_id"`
	Model     string `json:"model,omitempty"`
	Route     string `json:"route"`
	Method    string `json:"method"`
	AgeMS     int64  `json:"age_ms"`
	BodyBytes int64  `json:"body_bytes"`
}

type DiagnosticRequestGroup struct {
	Key       string `json:"key"`
	Count     int    `json:"count"`
	BodyBytes int64  `json:"body_bytes"`
	OldestMS  int64  `json:"oldest_ms"`
}

type DiagnosticRequestStats struct {
	Active    int64                    `json:"active"`
	Tracked   int                      `json:"tracked"`
	Untracked int64                    `json:"untracked"`
	ByUser    []DiagnosticRequestGroup `json:"by_user"`
	ByChannel []DiagnosticRequestGroup `json:"by_channel"`
	ByModel   []DiagnosticRequestGroup `json:"by_model"`
	Oldest    []DiagnosticRequest      `json:"oldest"`
	Largest   []DiagnosticRequest      `json:"largest_bodies"`
}

var diagnosticRequests = struct {
	sync.Mutex
	active map[*gin.Context]diagnosticRequest
}{active: make(map[*gin.Context]diagnosticRequest)}

func GetMemoryDiagnosticStats() any {
	result := DiagnosticRequestStats{Active: GetStats().ActiveConnections}
	rows := make([]DiagnosticRequest, 0)
	diagnosticRequests.Lock()
	for _, entry := range diagnosticRequests.active {
		c := entry.context
		bodyBytes := entry.declaredBytes
		if value, ok := c.Get(common.KeyBodyStorage); ok {
			if storage, ok := value.(common.BodyStorage); ok {
				bodyBytes = storage.Size()
			}
		}
		model := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
		if len(model) > 128 || strings.ContainsFunc(model, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r))
		}) {
			model = "(omitted)"
		}
		rows = append(rows, DiagnosticRequest{
			RequestID: c.GetString(common.RequestIdKey),
			UserID:    common.GetContextKeyInt(c, constant.ContextKeyUserId),
			ChannelID: common.GetContextKeyInt(c, constant.ContextKeyChannelId),
			Model:     model, Route: entry.route, Method: entry.method,
			AgeMS: time.Since(entry.started).Milliseconds(), BodyBytes: bodyBytes,
		})
	}
	diagnosticRequests.Unlock()
	result.Tracked = len(rows)
	result.Untracked = max(0, result.Active-int64(result.Tracked))
	users, channels, models := make(map[string]DiagnosticRequestGroup), make(map[string]DiagnosticRequestGroup), make(map[string]DiagnosticRequestGroup)
	for _, row := range rows {
		for _, group := range []struct {
			key    string
			values map[string]DiagnosticRequestGroup
		}{{strconv.Itoa(row.UserID), users}, {strconv.Itoa(row.ChannelID), channels}, {row.Model, models}} {
			current := group.values[group.key]
			current.Key = group.key
			current.Count++
			current.BodyBytes += max(0, row.BodyBytes)
			current.OldestMS = max(current.OldestMS, row.AgeMS)
			group.values[group.key] = current
		}
	}
	result.ByUser = topDiagnosticGroups(users)
	result.ByChannel = topDiagnosticGroups(channels)
	result.ByModel = topDiagnosticGroups(models)
	slices.SortFunc(rows, func(a, b DiagnosticRequest) int { return cmp.Compare(b.AgeMS, a.AgeMS) })
	result.Oldest = append([]DiagnosticRequest{}, rows[:min(50, len(rows))]...)
	slices.SortFunc(rows, func(a, b DiagnosticRequest) int { return cmp.Compare(b.BodyBytes, a.BodyBytes) })
	result.Largest = append([]DiagnosticRequest{}, rows[:min(50, len(rows))]...)
	return result
}

func topDiagnosticGroups(values map[string]DiagnosticRequestGroup) []DiagnosticRequestGroup {
	rows := slices.Collect(maps.Values(values))
	slices.SortFunc(rows, func(a, b DiagnosticRequestGroup) int {
		if n := cmp.Compare(b.Count, a.Count); n != 0 {
			return n
		}
		return strings.Compare(a.Key, b.Key)
	})
	return rows[:min(20, len(rows))]
}
