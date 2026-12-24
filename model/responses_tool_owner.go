package model

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store only an opaque user/token/session/call fingerprint and its channel.
// The slot bounds table size; an unrelated live occupant is never replaced.
type ResponsesToolOwner struct {
	Slot        int    `gorm:"primaryKey;autoIncrement:false"`
	Fingerprint string `gorm:"type:char(64);not null"`
	ChannelID   int    `gorm:"not null"`
	ExpiresAt   int64  `gorm:"not null;index"`
}

const toolOwnerTTL = time.Hour

var nextToolOwnerPrune atomic.Int64

func NewResponsesToolOwner(scope, kind, id string) ResponsesToolOwner {
	sum := sha256.Sum256([]byte(scope + "\x00" + kind + "\x00" + id))
	return ResponsesToolOwner{
		Slot:        int(binary.BigEndian.Uint32(sum[:4]) >> 12),
		Fingerprint: hex.EncodeToString(sum[:]),
	}
}

func SaveResponsesToolOwners(keys []ResponsesToolOwner, channelID int) error {
	if channelID <= 0 || len(keys) == 0 {
		return nil
	}
	now := time.Now().Unix()
	if next := nextToolOwnerPrune.Load(); now >= next && nextToolOwnerPrune.CompareAndSwap(next, now+60) {
		// Lock expired slots in the same order as publishers. A bounded sweep
		// never holds the entire table; reads always enforce the deadline.
		err := DB.Transaction(func(tx *gorm.DB) error {
			var slots []int
			if err := tx.Model(&ResponsesToolOwner{}).Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("expires_at <= ?", now).Order("slot").Limit(1024).Pluck("slot", &slots).Error; err != nil {
				return err
			}
			if len(slots) == 0 {
				return nil
			}
			return tx.Where("slot IN ? AND expires_at <= ?", slots, now).Delete(&ResponsesToolOwner{}).Error
		})
		if err != nil {
			return err
		}
	}
	// Overlapping transactions acquire slots in the same order.
	rows := slices.Clone(keys)
	slices.SortFunc(rows, func(a, b ResponsesToolOwner) int { return strings.Compare(a.Fingerprint, b.Fingerprint) })
	expires := now + int64(toolOwnerTTL/time.Second)
	return DB.Transaction(func(tx *gorm.DB) error {
		for _, row := range rows {
			row.ChannelID, row.ExpiresAt = channelID, expires
			// Order matters on MySQL, which evaluates assignments left to right.
			// An unrelated live fingerprint keeps all its fields; two channels
			// claiming the same live fingerprint leave it unusable until expiry.
			conflict := clause.OnConflict{
				Columns: []clause.Column{{Name: "slot"}},
				DoUpdates: clause.Set{
					{Column: clause.Column{Name: "channel_id"}, Value: gorm.Expr(
						"CASE WHEN responses_tool_owners.expires_at <= ? THEN ? WHEN responses_tool_owners.fingerprint = ? AND responses_tool_owners.channel_id <> ? THEN 0 ELSE responses_tool_owners.channel_id END",
						now, channelID, row.Fingerprint, channelID)},
					{Column: clause.Column{Name: "fingerprint"}, Value: gorm.Expr(
						"CASE WHEN responses_tool_owners.expires_at <= ? THEN ? ELSE responses_tool_owners.fingerprint END", now, row.Fingerprint)},
					{Column: clause.Column{Name: "expires_at"}, Value: gorm.Expr(
						"CASE WHEN responses_tool_owners.expires_at <= ? OR responses_tool_owners.fingerprint = ? THEN ? ELSE responses_tool_owners.expires_at END", now, row.Fingerprint, expires)},
				},
			}
			if err := tx.Clauses(conflict).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

var ErrAmbiguousToolOwner = errors.New("tool results do not share a confirmed channel; provide the complete call and result history")

// ResponsesToolOwnerChannel requires every unresolved output to have the same
// live owner. A missing, collided, or ambiguous key provides no routing hint.
func ResponsesToolOwnerChannel(keys []ResponsesToolOwner) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	slots := make([]int, 0, len(keys))
	for _, k := range keys {
		slots = append(slots, k.Slot)
	}
	var rows []ResponsesToolOwner
	if err := DB.Where("slot IN ? AND expires_at > ?", slots, time.Now().Unix()).Find(&rows).Error; err != nil {
		return 0, err
	}
	found := make(map[string]int, len(rows))
	for _, row := range rows {
		found[row.Fingerprint] = row.ChannelID
	}
	owner := 0
	missing := false
	for _, key := range keys {
		id, ok := found[key.Fingerprint]
		if !ok {
			missing = true
			continue
		}
		if id == 0 || (owner > 0 && owner != id) {
			return 0, ErrAmbiguousToolOwner
		}
		owner = id
	}
	if owner > 0 && missing {
		return 0, ErrAmbiguousToolOwner
	}
	return owner, nil
}
