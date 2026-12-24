package middleware

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

var activeRelayRequests atomic.Int64

// SystemPerformanceCheck 检查系统性能中间件
func SystemPerformanceCheck() gin.HandlerFunc {
	return func(c *gin.Context) {
		// All protected relay routes share a single process-wide budget.
		// Reserve before downstream middleware reads the body or starts billing.
		// Keep the slot through streaming and internal channel retries. A
		// WebSocket holds one slot for its entire (serial-request) session.
		limit := int64(common.GetPerformanceMonitorConfig().MaxRelayConcurrency)
		for {
			active := activeRelayRequests.Load()
			if limit > 0 && active >= limit {
				err := types.NewErrorWithStatusCode(fmt.Errorf("relay concurrency limit reached; retry later"), "relay_concurrency_exceeded", http.StatusTooManyRequests)
				c.Header("Retry-After", "5")
				if strings.HasPrefix(c.Request.URL.Path, "/v1/messages") {
					c.JSON(err.StatusCode, gin.H{"error": err.ToClaudeError()})
				} else {
					c.JSON(err.StatusCode, gin.H{"error": err.ToOpenAIError()})
				}
				c.Abort()
				return
			}
			if activeRelayRequests.CompareAndSwap(active, active+1) {
				break
			}
		}
		defer activeRelayRequests.Add(-1)
		// 仅检查 Relay 接口 (/v1, /v1beta 等)
		// 这里简单判断路径前缀，可以根据实际路由调整
		path := c.Request.URL.Path
		if strings.HasPrefix(path, "/v1/messages") {
			if err := checkSystemPerformance(); err != nil {
				c.JSON(err.StatusCode, gin.H{
					"error": err.ToClaudeError(),
				})
				c.Abort()
				return
			}
		} else {
			if err := checkSystemPerformance(); err != nil {
				c.JSON(err.StatusCode, gin.H{
					"error": err.ToOpenAIError(),
				})
				c.Abort()
				return
			}
		}
		c.Next()
	}
}

// checkSystemPerformance 检查系统性能是否超过阈值
func checkSystemPerformance() *types.NewAPIError {
	config := common.GetPerformanceMonitorConfig()
	if !config.Enabled {
		return nil
	}

	status := common.GetSystemStatus()

	// 检查 CPU
	if config.CPUThreshold > 0 && int(status.CPUUsage) > config.CPUThreshold {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("system cpu overloaded (current: %.1f%%, threshold: %d%%)", status.CPUUsage, config.CPUThreshold),
			"system_cpu_overloaded", http.StatusServiceUnavailable)
	}

	// 检查内存
	if config.MemoryThreshold > 0 && int(status.MemoryUsage) > config.MemoryThreshold {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("system memory overloaded (current: %.1f%%, threshold: %d%%)", status.MemoryUsage, config.MemoryThreshold),
			"system_memory_overloaded", http.StatusServiceUnavailable)
	}

	// 检查磁盘
	if config.DiskThreshold > 0 && int(status.DiskUsage) > config.DiskThreshold {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("system disk overloaded (current: %.1f%%, threshold: %d%%)", status.DiskUsage, config.DiskThreshold),
			"system_disk_overloaded", http.StatusServiceUnavailable)
	}

	return nil
}
