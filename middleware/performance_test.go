package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type admissionUnreadBody struct{ reads int }

func (b *admissionUnreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (b *admissionUnreadBody) Close() error             { return nil }

func TestRelayAdmissionAcrossRoutesAndConfigChanges(t *testing.T) {
	old := common.GetPerformanceMonitorConfig()
	t.Cleanup(func() { common.SetPerformanceMonitorConfig(old) })
	common.SetPerformanceMonitorConfig(common.PerformanceMonitorConfig{MaxRelayConcurrency: 1})
	entered := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	router := gin.New()
	router.POST("/v1/chat/completions", SystemPerformanceCheck(), func(c *gin.Context) {
		close(entered)
		<-c.Request.Context().Done()
		c.Status(http.StatusNoContent)
	})
	called := 0
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		router.POST(path, SystemPerformanceCheck(), func(c *gin.Context) {
			called++ // Represents downstream parsing, billing and upstream dispatch.
			c.Status(http.StatusNoContent)
		})
	}
	go func() {
		defer close(finished)
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx))
	}()
	<-entered
	t.Cleanup(func() { cancel(); <-finished })
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		body := &admissionUnreadBody{}
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Body = body
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.Equal(t, "5", w.Header().Get("Retry-After"))
		assert.Contains(t, w.Body.String(), "relay concurrency limit reached")
		assert.Zero(t, body.reads)
		assert.Zero(t, called)
	}
	// Changing the limit is effective for new admissions without replacing
	// the middleware or terminating the already admitted request.
	common.SetPerformanceMonitorConfig(common.PerformanceMonitorConfig{MaxRelayConcurrency: 2})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
	common.SetPerformanceMonitorConfig(common.PerformanceMonitorConfig{MaxRelayConcurrency: 1})
	cancel()
	<-finished
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	assert.Equal(t, http.StatusNoContent, w.Code, "cancellation must release the slot")
}

func TestRelayAdmissionReleasesOnPanicAndAbort(t *testing.T) {
	old := common.GetPerformanceMonitorConfig()
	t.Cleanup(func() { common.SetPerformanceMonitorConfig(old) })
	common.SetPerformanceMonitorConfig(common.PerformanceMonitorConfig{MaxRelayConcurrency: 1})
	router := gin.New()
	router.Use(gin.RecoveryWithWriter(io.Discard), SystemPerformanceCheck())
	router.POST("/panic", func(*gin.Context) { panic("test") })
	router.POST("/abort", func(c *gin.Context) { c.AbortWithStatus(http.StatusBadRequest) })
	router.POST("/ok", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/panic", http.StatusInternalServerError}, {"/ok", http.StatusNoContent},
		{"/abort", http.StatusBadRequest}, {"/ok", http.StatusNoContent},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, nil))
		assert.Equal(t, tc.status, w.Code)
	}
}

func TestRelayAdmissionConcurrentBurst(t *testing.T) {
	old := common.GetPerformanceMonitorConfig()
	t.Cleanup(func() { common.SetPerformanceMonitorConfig(old) })
	common.SetPerformanceMonitorConfig(common.PerformanceMonitorConfig{MaxRelayConcurrency: 2})
	start, release := make(chan struct{}), make(chan struct{})
	results := make(chan int, 8)
	router := gin.New()
	router.POST("/v1/responses", SystemPerformanceCheck(), func(c *gin.Context) {
		results <- http.StatusNoContent
		<-release
		c.Status(http.StatusNoContent)
	})
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			<-start
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
			if w.Code != http.StatusNoContent {
				results <- w.Code
			}
		})
	}
	close(start)
	counts := map[int]int{}
	for range 8 {
		counts[<-results]++
	}
	close(release)
	workers.Wait()
	assert.Equal(t, 2, counts[http.StatusNoContent])
	assert.Equal(t, 6, counts[http.StatusTooManyRequests])
}
