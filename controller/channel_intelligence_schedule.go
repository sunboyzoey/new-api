package controller

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Rules, execution cursors and drawings belong to this server's local history.
// Only one gateway process may own a directory. In multi-node installations,
// configure monitoring on one master; do not share the directory live.
type channelIntelligenceRule struct {
	ID                  string `json:"id"`
	ChannelID           int    `json:"channel_id"`
	OwnerID             int    `json:"owner_id"`
	Revision            string `json:"revision"`
	Model               string `json:"model"`
	ReasoningEffort     string `json:"reasoning_effort"`
	Endpoint            string `json:"endpoint"`
	Enabled             bool   `json:"enabled"`
	IntervalMinutes     int    `json:"interval_minutes"`
	TimeoutSeconds      int    `json:"timeout_seconds"`
	FailureThreshold    int    `json:"failure_threshold"`
	HistoryLimit        int    `json:"history_limit"`
	NextRunAt           int64  `json:"next_run_at"`
	LastRunAt           int64  `json:"last_run_at"`
	LastResultID        string `json:"last_result_id,omitempty"`
	LastStatus          string `json:"last_status,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	PauseReason         string `json:"pause_reason,omitempty"`
}

type channelIntelligenceSchedules struct {
	mu      sync.Mutex
	history *channelIntelligenceHistory
}

var intelligenceSchedules = &channelIntelligenceSchedules{history: intelligenceHistory}
var intelligenceSchedulerOnce sync.Once

func (s *channelIntelligenceSchedules) loadLocked() ([]channelIntelligenceRule, error) {
	file, err := os.Open(filepath.Join(filepath.Dir(s.history.directory(1)), "schedules.json"))
	if errors.Is(err, os.ErrNotExist) {
		return []channelIntelligenceRule{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 1<<20 {
		return nil, errors.New("schedule file too large")
	}
	var rules []channelIntelligenceRule
	if err := common.Unmarshal(data, &rules); err != nil {
		return nil, err
	}
	if rules == nil {
		rules = []channelIntelligenceRule{}
	}
	return rules, nil
}

func (s *channelIntelligenceSchedules) saveLocked(rules []channelIntelligenceRule) error {
	data, err := common.Marshal(rules)
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return errors.New("schedule file too large")
	}
	dir := filepath.Dir(s.history.directory(1))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".schedules-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(dir, "schedules.json"))
}

func (rule channelIntelligenceRule) nextRun(now int64) int64 {
	// Stable per-rule jitter spreads even a large import over the next minute.
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(rule.ID))
	jitter := int64(hash.Sum32() % 60)
	if int64(rule.IntervalMinutes) > (math.MaxInt64-now-jitter)/60 {
		return math.MaxInt64
	}
	return now + int64(rule.IntervalMinutes)*60 + jitter
}

func (rule channelIntelligenceRule) validate(channel *model.Channel) error {
	options := channelIntelligenceOptions{Model: rule.Model, ReasoningEffort: rule.ReasoningEffort, Endpoint: rule.Endpoint}
	if len(rule.Model) > 256 {
		return errors.New("Invalid monitoring configuration")
	}
	if err := options.normalize(channel); err != nil {
		return err
	}
	if rule.IntervalMinutes < 1 || rule.TimeoutSeconds < 30 || rule.TimeoutSeconds > 180 || rule.FailureThreshold < 0 || rule.FailureThreshold > 20 || rule.HistoryLimit < 10 || rule.HistoryLimit > 1000 {
		return errors.New("Invalid monitoring limits")
	}
	return nil
}

func GetChannelIntelligenceSchedules(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid channel ID"})
		return
	}
	intelligenceSchedules.mu.Lock()
	rules, err := intelligenceSchedules.loadLocked()
	intelligenceSchedules.mu.Unlock()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	items := make([]channelIntelligenceRule, 0)
	for _, rule := range rules {
		if rule.ChannelID == id {
			items = append(items, rule)
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"items": items, "scheduler_enabled": common.IsMasterNode && common.GetEnvOrDefaultBool("CHANNEL_INTELLIGENCE_SCHEDULER_ENABLED", true)}})
}

// PUT creates or updates one rule. Runtime counters, ownership and next_run_at
// are always server-owned; clients cannot schedule immediate replay bursts.
func SaveChannelIntelligenceSchedule(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid channel ID"})
		return
	}
	var input channelIntelligenceRule
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := common.DecodeJson(c.Request.Body, &input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid monitoring configuration"})
		return
	}
	channel, err := model.GetChannelById(id, false)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Channel not found"})
		return
	}
	if err := input.validate(channel); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	if c.GetInt("id") <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Unauthorized"})
		return
	}
	s := intelligenceSchedules
	s.mu.Lock()
	defer s.mu.Unlock()
	rules, err := s.loadLocked()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	index := slices.IndexFunc(rules, func(rule channelIntelligenceRule) bool { return rule.ID == input.ID && rule.ChannelID == id })
	if input.ID != "" && index < 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Monitoring rule not found"})
		return
	}
	count := 0
	for _, rule := range rules {
		if rule.ChannelID == id {
			count++
		}
	}
	if index < 0 && (count >= 10 || len(rules) >= 500) {
		c.JSON(http.StatusConflict, gin.H{"success": false, "message": "Monitoring rule limit reached"})
		return
	}
	rule := channelIntelligenceRule{
		ID: input.ID, ChannelID: id, OwnerID: c.GetInt("id"), Revision: common.GetUUID(),
		Model: input.Model, ReasoningEffort: input.ReasoningEffort, Endpoint: input.Endpoint,
		Enabled: input.Enabled, IntervalMinutes: input.IntervalMinutes, TimeoutSeconds: input.TimeoutSeconds,
		FailureThreshold: input.FailureThreshold, HistoryLimit: input.HistoryLimit,
	}
	if index >= 0 {
		previous := rules[index]
		rule.LastResultID, rule.LastRunAt, rule.LastStatus = previous.LastResultID, previous.LastRunAt, previous.LastStatus
		rule.ConsecutiveFailures = previous.ConsecutiveFailures
	} else {
		rule.ID = common.GetUUID()
	}
	if rule.Enabled {
		rule.NextRunAt = rule.nextRun(time.Now().Unix())
	}
	if index < 0 {
		rules = append(rules, rule)
	} else {
		rules[index] = rule
	}
	if err := s.saveLocked(rules); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": rule})
}

func DeleteChannelIntelligenceSchedule(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid channel ID"})
		return
	}
	s := intelligenceSchedules
	s.mu.Lock()
	defer s.mu.Unlock()
	rules, err := s.loadLocked()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	index := slices.IndexFunc(rules, func(rule channelIntelligenceRule) bool { return rule.ChannelID == id && rule.ID == c.Param("rule_id") })
	if index < 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Monitoring rule not found"})
		return
	}
	rules = slices.Delete(rules, index, index+1)
	if err := s.saveLocked(rules); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// takeDue advances the cursor before submitting work. Missed intervals and
// busy channels are skipped, never queued for catch-up after an outage.
func (s *channelIntelligenceSchedules) takeDue(now int64, startup bool) ([]channelIntelligenceRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rules, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	due := make([]channelIntelligenceRule, 0)
	changed := false
	for i := range rules {
		rule := &rules[i]
		if !rule.Enabled || rule.NextRunAt > now {
			continue
		}
		if !startup {
			due = append(due, *rule)
		}
		rule.NextRunAt = rule.nextRun(now)
		changed = true
	}
	if changed {
		err = s.saveLocked(rules)
	}
	return due, err
}

func (s *channelIntelligenceSchedules) pause(rule channelIntelligenceRule, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rules, err := s.loadLocked()
	if err != nil {
		common.SysError("intelligence monitoring configuration unavailable")
		return
	}
	for i := range rules {
		if rules[i].ID == rule.ID && rules[i].Revision == rule.Revision {
			rules[i].Enabled, rules[i].NextRunAt, rules[i].PauseReason = false, 0, reason
			if err := s.saveLocked(rules); err != nil {
				common.SysError("intelligence monitoring pause could not be saved")
			}
			return
		}
	}
}

func (s *channelIntelligenceSchedules) recordCompletion(rule channelIntelligenceRule, row channelIntelligenceResult) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rules, err := s.loadLocked()
	if err != nil {
		return false, err
	}
	for i := range rules {
		current := &rules[i]
		if current.ID != rule.ID || current.Revision != rule.Revision {
			continue
		}
		current.LastResultID, current.LastRunAt, current.LastStatus = row.ID, row.StartedAt, row.Status
		if row.Status == "pending_review" {
			current.ConsecutiveFailures = 0
		} else {
			current.ConsecutiveFailures++
		}
		alert := current.FailureThreshold > 0 && current.ConsecutiveFailures == current.FailureThreshold
		return alert, s.saveLocked(rules)
	}
	return false, nil
}

func (s *channelIntelligenceSchedules) run(rule channelIntelligenceRule) {
	// Check for edits/deletion between the due scan and execution.
	s.mu.Lock()
	rules, err := s.loadLocked()
	valid := slices.ContainsFunc(rules, func(current channelIntelligenceRule) bool {
		return current.ID == rule.ID && current.Revision == rule.Revision && current.Enabled
	})
	s.mu.Unlock()
	if err != nil || !valid {
		return
	}
	channel, err := model.GetChannelById(rule.ChannelID, true)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		common.SysError("intelligence monitoring channel lookup failed")
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) || channel == nil || channel.Status != common.ChannelStatusEnabled {
		s.pause(rule, "Channel unavailable or disabled")
		return
	}
	if err := rule.validate(channel); err != nil {
		s.pause(rule, "Model or monitoring configuration unavailable")
		return
	}
	user, err := model.GetUserById(rule.OwnerID, false)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		common.SysError("intelligence monitoring owner lookup failed")
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) || user == nil || user.Status != common.UserStatusEnabled || user.Role < common.RoleAdminUser || !authz.Can(user.Id, user.Role, authz.ChannelOperate) {
		s.pause(rule, "Monitoring owner unavailable")
		return
	}
	options := channelIntelligenceOptions{Model: rule.Model, ReasoningEffort: rule.ReasoningEffort, Endpoint: rule.Endpoint, TimeoutSeconds: rule.TimeoutSeconds}
	_ = options.normalize(channel)
	row := channelIntelligenceResult{
		ChannelID: channel.Id, ChannelName: channel.Name, Model: options.Model,
		ReasoningEffort: options.ReasoningEffort, Endpoint: options.Endpoint, TemplateVersion: channelIntelligenceTemplate,
		Source: "scheduled", RuleID: rule.ID, ScheduledAt: rule.NextRunAt * 1000,
	}
	if err := s.history.start(&row); err != nil {
		return
	}
	// start reserves the shared manual/scheduled slot before launching work.
	go s.execute(rule, row, channel, options, user.Id, user.Group)
}

func (s *channelIntelligenceSchedules) execute(rule channelIntelligenceRule, row channelIntelligenceResult, channel *model.Channel, options channelIntelligenceOptions, userID int, group string) {
	defer func() {
		if recover() != nil {
			common.SysError("intelligence monitoring completion failed")
		}
	}()
	completed := runChannelIntelligenceTest(s.history, row, channel, options, userID, group)
	alert, err := s.recordCompletion(rule, completed)
	if err != nil {
		common.SysError("intelligence monitoring completion could not be saved")
		alert = false
	}
	if err := s.history.pruneScheduled(rule.ChannelID, rule.ID, rule.HistoryLimit); err != nil {
		common.SysError("intelligence monitoring history cleanup failed")
	}
	if alert {
		service.NotifyRootUser(dto.NotifyTypeChannelTest, "Channel intelligence monitoring failed",
			fmt.Sprintf("Channel %d, model %s, rule %s reached %d consecutive failures. Latest result: %s (%s).", rule.ChannelID, rule.Model, rule.ID, rule.FailureThreshold, row.ID, completed.Status))
	}
}

func (h *channelIntelligenceHistory) pruneScheduled(channelID int, ruleID string, keep int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	entries, err := os.ReadDir(h.directory(channelID))
	if err != nil {
		return err
	}
	ids := make([]string, 0)
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if entry.IsDir() || !ok {
			continue
		}
		if !intelligenceRecordID.MatchString(id) {
			continue
		}
		row, err := h.readLocked(channelID, id)
		if err != nil {
			return err
		}
		if row.Source == "scheduled" && row.RuleID == ruleID && row.Status != "running" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids[:max(0, len(ids)-keep)] {
		if err := os.Remove(filepath.Join(h.directory(channelID), id+".json")); err != nil {
			return err
		}
	}
	return nil
}

func StartChannelIntelligenceScheduler() {
	intelligenceSchedulerOnce.Do(func() {
		if !common.IsMasterNode || !common.GetEnvOrDefaultBool("CHANNEL_INTELLIGENCE_SCHEDULER_ENABLED", true) {
			return
		}
		go intelligenceSchedules.serve(context.Background())
	})
}

func (s *channelIntelligenceSchedules) serve(ctx context.Context) {
	defer func() {
		if recover() != nil {
			common.SysError("intelligence monitoring scheduler stopped unexpectedly")
		}
	}()
	if _, err := s.takeDue(time.Now().Unix(), true); err != nil {
		common.SysError("intelligence monitoring startup configuration unavailable")
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			due, err := s.takeDue(now.Unix(), false)
			if err != nil {
				common.SysError("intelligence monitoring configuration unavailable")
				continue
			}
			for _, rule := range due {
				s.run(rule)
			}
		}
	}
}
