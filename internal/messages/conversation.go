package messages

import (
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Only rekey rows that reproduce the old exporter hash. Preserve supplied IDs.
func rekeyMessage(row *Message) error {
	old, originalSource := row.ConversationID, row.SourceID
	if strings.HasPrefix(old, "local_") {
		if old == participantKey(row.Properties, true) || old == participantKey(row.Properties, false) {
			row.ConversationID = conversationKey(row.Properties)
		}
	} else if strings.HasPrefix(old, "group_") {
		raw, _ := row.Properties["conversationURL"].(string)
		thread := conversationFromURL(raw)
		if old == thread.prior {
			row.ConversationID = thread.id
		}
	}
	if row.SourceID == "" {
		row.SourceID = projectedGUID(row.Properties)
	}
	if old == row.ConversationID && row.SourceID == originalSource {
		return nil
	}
	current, err := normalize(row.Fields)
	if err != nil {
		return err
	}
	if current.ID != row.ID {
		row.ReimportID = current.ID
	}
	return nil
}

func migrateConversationKeys(tx *gorm.DB) error {
	var state checkpoint
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&state, 1).Error; err != nil {
		return err
	}
	if state.GroupingVersion >= 2 {
		return nil
	}
	var rows []Message
	result := tx.Where("conversation_id LIKE ? OR conversation_id LIKE ? OR (source_id = ? AND properties IS NOT NULL)", "local_%", "group_%", "").FindInBatches(&rows, 64, func(db *gorm.DB, _ int) error {
		for _, row := range rows {
			prior := row.Fields
			if err := rekeyMessage(&row); err != nil {
				return err
			}
			if prior.ConversationID != row.ConversationID || prior.SourceID != row.SourceID {
				if err := db.Model(&row).Select("SourceID", "ConversationID", "ReimportID").Updates(&row).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if result.Error != nil {
		return result.Error
	}
	return tx.Model(&state).Update("grouping_version", 2).Error
}

// Resolve old staged rows and migrated fallback IDs under the timeline lock.
// A retry must hit the existing primary key, preserving outbox idempotency.
func resolveReimports(tx *gorm.DB, rows []Message) error {
	var ids []string
	for i := range rows {
		row := &rows[i]
		if strings.HasPrefix(row.ConversationID, "local_") || strings.HasPrefix(row.ConversationID, "group_") || row.SourceID == "" {
			if err := rekeyMessage(row); err != nil {
				return err
			}
		}
		if row.SourceID == "" || projectedGUID(row.Properties) == row.SourceID {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var matches []Message
	if err := tx.Select("id", "reimport_id").Where("reimport_id IN ?", ids).Find(&matches).Error; err != nil {
		return err
	}
	aliases := make(map[string]string, len(matches))
	for _, old := range matches {
		aliases[old.ReimportID] = old.ID
	}
	for i := range rows {
		if id, ok := aliases[rows[i].ID]; ok {
			rows[i].ID = id
		}
	}
	return nil
}

// The previous phone exporter wrote only whole seconds. On the inclusive
// overlap, bind each old fallback hash to at most one precise observation.
// Preserve the published primary key and the original outbox entry. The
// checkpoint lock serializes claims across pages, retries and other scans.
func bindLegacySecond(tx *gorm.DB, rows []Message, from time.Time) error {
	candidates := make(map[string]string)
	var ids []string
	for i := range rows {
		row := &rows[i]
		if row.Properties["datePrecision"] != "microseconds" || row.SourceID != "" ||
			row.Date == nil || !row.Date.Truncate(time.Second).Equal(from) {
			continue
		}
		coarse := row.Fields
		coarse.Date = &from
		old, err := normalize(coarse)
		if err != nil {
			return err
		}
		// A true whole-second match owns the old row even if it occurs
		// after a fractional peer in the same page.
		if _, seen := candidates[old.ID]; !seen {
			ids = append(ids, old.ID)
			candidates[old.ID] = row.ID
		}
		if row.Date.Equal(from) {
			candidates[old.ID] = row.ID
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// Do not hide an already published precise row on a later overlap.
	lookup := make([]string, 0, 2*len(ids))
	for _, id := range ids {
		lookup = append(lookup, id, candidates[id])
	}
	var oldRows []Message
	if err := tx.Select("id", "properties", "reimport_id").Where("id IN ? AND source_id = ?", lookup, "").Find(&oldRows).Error; err != nil {
		return err
	}
	known := make(map[string]bool, len(oldRows))
	for _, row := range oldRows {
		known[row.ID] = true
	}
	claimed := make(map[string]string)
	for _, old := range oldRows {
		precise, eligible := candidates[old.ID]
		if !eligible || old.ReimportID != "" || old.Properties["datePrecision"] == "microseconds" || (precise != old.ID && known[precise]) {
			continue
		}
		if err := tx.Model(&old).Update("reimport_id", precise).Error; err != nil {
			return err
		}
		claimed[precise] = old.ID
	}
	for i := range rows {
		if id, ok := claimed[rows[i].ID]; ok {
			rows[i].ID = id
		}
	}
	return nil
}
