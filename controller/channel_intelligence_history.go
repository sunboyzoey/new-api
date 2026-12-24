package controller

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// This history deliberately lives on the gateway's local disk, not in the
// management database or public group-monitor history. Share the configured
// directory only between a gateway and its backups, not between live instances.
type channelIntelligenceHistory struct {
	mu     sync.Mutex
	dir    string
	active map[int]string
}

type channelIntelligenceResult struct {
	Source          string `json:"source,omitempty"`
	RuleID          string `json:"rule_id,omitempty"`
	ScheduledAt     int64  `json:"scheduled_at,omitempty"`
	ID              string `json:"id"`
	ChannelID       int    `json:"channel_id"`
	ChannelName     string `json:"channel_name"`
	Model           string `json:"model"`
	UpstreamModel   string `json:"upstream_model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort"`
	Endpoint        string `json:"endpoint"`
	TemplateVersion string `json:"template_version"`
	StartedAt       int64  `json:"started_at"`
	FinishedAt      int64  `json:"finished_at,omitempty"`
	DurationMS      int64  `json:"duration_ms,omitempty"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	Output          string `json:"output,omitempty"`
	SVG             string `json:"svg,omitempty"`
}

var intelligenceHistory = &channelIntelligenceHistory{active: make(map[int]string)}
var intelligenceRecordID = regexp.MustCompile(`^[0-9]{13}-[a-f0-9]{32}$`)

var errIntelligenceBusy = errors.New("Another intelligence test is already running; try again later")

func (h *channelIntelligenceHistory) directory(channelID int) string {
	dir := h.dir
	if dir == "" {
		dir = os.Getenv("CHANNEL_INTELLIGENCE_HISTORY_DIR")
		if dir == "" {
			dir = filepath.Join("data", "channel-intelligence-tests")
		}
	}
	return filepath.Join(dir, strconv.Itoa(channelID))
}

func (h *channelIntelligenceHistory) saveLocked(row channelIntelligenceResult) error {
	if row.ChannelID <= 0 || !intelligenceRecordID.MatchString(row.ID) {
		return errors.New("invalid intelligence history identity")
	}
	body, err := common.Marshal(row)
	if err != nil {
		return err
	}
	dir := h.directory(row.ChannelID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".result-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(body)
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
	return os.Rename(file.Name(), filepath.Join(dir, row.ID+".json"))
}

func (h *channelIntelligenceHistory) start(row *channelIntelligenceResult) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[row.ChannelID] != "" || len(h.active) >= 2 {
		return errIntelligenceBusy
	}
	row.StartedAt = time.Now().UnixMilli()
	row.ID = fmt.Sprintf("%013d-%s", row.StartedAt, common.GetUUID())
	row.Status = "running"
	if row.Source == "" {
		row.Source = "manual"
	}
	if err := h.saveLocked(*row); err != nil {
		return err
	}
	if h.active == nil {
		h.active = make(map[int]string)
	}
	h.active[row.ChannelID] = row.ID
	return nil
}

func (h *channelIntelligenceHistory) finish(row channelIntelligenceResult) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	defer delete(h.active, row.ChannelID)
	row.FinishedAt = time.Now().UnixMilli()
	row.DurationMS = row.FinishedAt - row.StartedAt
	return h.saveLocked(row)
}

func (h *channelIntelligenceHistory) readLocked(channelID int, id string) (channelIntelligenceResult, error) {
	var row channelIntelligenceResult
	if channelID <= 0 || !intelligenceRecordID.MatchString(id) {
		return row, os.ErrNotExist
	}
	file, err := os.Open(filepath.Join(h.directory(channelID), id+".json"))
	if err != nil {
		return row, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (2<<20)+1))
	if err != nil {
		return row, err
	}
	if len(data) > 2<<20 {
		return row, errors.New("intelligence history record too large")
	}
	if err := common.Unmarshal(data, &row); err != nil {
		return row, err
	}
	if row.ChannelID != channelID || row.ID != id {
		return row, errors.New("intelligence history identity mismatch")
	}
	// A previous process cannot complete an in-flight local test after restart.
	if row.Status == "running" && h.active[channelID] != id {
		row.Status = "interrupted"
		row.Error = "The test was interrupted; start a new test"
	}
	return row, nil
}

func (h *channelIntelligenceHistory) read(channelID int, id string) (channelIntelligenceResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readLocked(channelID, id)
}

func (h *channelIntelligenceHistory) list(channelID int, before string) ([]channelIntelligenceResult, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rows := make([]channelIntelligenceResult, 0, 20)
	entries, err := os.ReadDir(h.directory(channelID))
	if errors.Is(err, os.ErrNotExist) {
		return rows, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if ok && !entry.IsDir() && intelligenceRecordID.MatchString(id) && (before == "" || id < before) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	for _, id := range ids[:min(len(ids), 20)] {
		row, err := h.readLocked(channelID, id)
		if err != nil {
			return nil, "", err
		}
		row.Output, row.SVG = "", ""
		rows = append(rows, row)
	}
	if len(ids) > 20 {
		return rows, rows[len(rows)-1].ID, nil
	}
	return rows, "", nil
}
