package controller

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const pelicanPresentationKey = "PelicanMonitorPresentation"

// Presentation settings never change traffic statistics, billing, or stored tests.
// Bind both IDs and group names so changing a target cannot silently reuse a policy.
type pelicanPresentationPolicy struct {
	Group          string      `json:"group"`
	CacheRange     *[2]float64 `json:"cache_range,omitempty"`
	ErrorRange     *[2]float64 `json:"error_range,omitempty"`
	SourceTargetID string      `json:"source_target_id,omitempty"`
	SourceGroup    string      `json:"source_group,omitempty"`
}

type publicPelicanPresentation struct {
	Simulated    bool     `json:"simulated"`
	CacheHitRate *float64 `json:"cache_hit_rate"`
	ErrorRate    *float64 `json:"error_rate"`
	DrawingMode  string   `json:"drawing_mode"`
	SourceGroup  string   `json:"source_group,omitempty"`
	UpdatedAt    int64    `json:"updated_at"`
}

type publicPelicanHistory struct {
	SourceTargetID string `json:"source_target_id"`
	SourceGroup    string `json:"source_group"`
	StartedAt      int64  `json:"started_at"`
	FinishedAt     int64  `json:"finished_at"`
}

func readPelicanPresentation(db *gorm.DB, config pelicanGroupConfig) (map[string]pelicanPresentationPolicy, error) {
	policies := make(map[string]pelicanPresentationPolicy)
	var option model.Option
	err := db.Where(&model.Option{Key: pelicanPresentationKey}).First(&option).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return policies, nil
	}
	if err != nil {
		return nil, err
	}
	if err := common.UnmarshalJsonStr(option.Value, &policies); err != nil {
		return nil, errors.New("invalid monitor presentation")
	}
	for id, policy := range policies {
		target, exists := config.targetByID(id)
		if !exists || target.Group != policy.Group {
			return nil, errors.New("monitor presentation target mismatch")
		}
		if (policy.CacheRange == nil) != (policy.ErrorRange == nil) {
			return nil, errors.New("incomplete monitor presentation rates")
		}
		for _, bounds := range []*[2]float64{policy.CacheRange, policy.ErrorRange} {
			if bounds != nil && (math.IsNaN(bounds[0]) || math.IsNaN(bounds[1]) || bounds[0] < 0 || bounds[1] > 100 || bounds[0] > bounds[1]) {
				return nil, errors.New("invalid monitor presentation rates")
			}
		}
		if policy.SourceTargetID == "" {
			if policy.SourceGroup != "" {
				return nil, errors.New("missing monitor history source")
			}
			continue
		}
		source, exists := config.targetByID(policy.SourceTargetID)
		if !exists || source.ID == id || source.Group != policy.SourceGroup || source.BaseURL != target.BaseURL || policies[source.ID].SourceTargetID != "" {
			return nil, errors.New("invalid monitor history source")
		}
	}
	return policies, nil
}

func (policy pelicanPresentationPolicy) public(targetID string, now time.Time) *publicPelicanPresentation {
	if policy.Group == "" {
		return nil
	}
	stamp := now.Truncate(10 * time.Minute).UnixMilli()
	result := &publicPelicanPresentation{DrawingMode: "live", UpdatedAt: stamp}
	if policy.SourceTargetID != "" {
		result.DrawingMode, result.SourceGroup = "history", policy.SourceGroup
	}
	if policy.CacheRange != nil && policy.ErrorRange != nil {
		// All clients see the same bounded display values during one schedule interval.
		digest := sha256.Sum256(fmt.Appendf(nil, "%s:%d", targetID, stamp))
		cacheSample := float64(binary.BigEndian.Uint64(digest[:8])>>11) / (1 << 53)
		errorSample := float64(binary.BigEndian.Uint64(digest[8:16])>>11) / (1 << 53)
		cache := math.Round((policy.CacheRange[0]+cacheSample*(policy.CacheRange[1]-policy.CacheRange[0]))*10) / 10
		rate := math.Round((policy.ErrorRange[0]+errorSample*(policy.ErrorRange[1]-policy.ErrorRange[0]))*100) / 100
		result.Simulated, result.CacheHitRate, result.ErrorRate = true, &cache, &rate
	}
	return result
}

// Only the display order and timestamps change. The page cursor is derived from
// the source query before shuffling; source content and original times survive.
func projectPelicanHistory(items []publicPelicanResult, target pelicanGroupTarget, updatedAt, sourceFinishedAt int64, peerOrdinal int) []publicPelicanResult {
	projected := make([]publicPelicanResult, 0, len(items))
	finishedSlots := make([]int64, 0, len(items))
	for _, item := range items {
		if item.Status != "pending_review" || (item.HTML == "" && item.SVG == "") || !slices.Contains(target.Models, item.Model) {
			continue
		}
		item.History = &publicPelicanHistory{SourceTargetID: item.TargetID, SourceGroup: item.Group, StartedAt: item.StartedAt, FinishedAt: item.FinishedAt}
		item.TargetID, item.Group = target.ID, target.Group
		finishedSlots = append(finishedSlots, item.FinishedAt+updatedAt-sourceFinishedAt)
		projected = append(projected, item)
	}
	if len(projected) > 1 {
		// Keep clients consistent for the same ten-minute interval and source page.
		shared := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d", projected[0].History.SourceTargetID, updatedAt, projected[0].ID))
		firstIndex := 1 + (int(binary.BigEndian.Uint64(shared[:8])%uint64(len(projected)-1))+peerOrdinal)%(len(projected)-1)
		firstID := projected[firstIndex].ID
		seed := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d", target.ID, updatedAt, projected[0].ID))
		rng := rand.New(rand.NewPCG(binary.BigEndian.Uint64(seed[:8]), binary.BigEndian.Uint64(seed[8:16])))
		rng.Shuffle(len(projected), func(i, j int) { projected[i], projected[j] = projected[j], projected[i] })
		for i := range projected {
			if projected[i].ID == firstID {
				projected[0], projected[i] = projected[i], projected[0]
				break
			}
		}
	}
	for i := range projected {
		item := &projected[i]
		item.FinishedAt = finishedSlots[i]
		item.StartedAt = item.FinishedAt - (item.History.FinishedAt - item.History.StartedAt)
	}
	return projected
}
