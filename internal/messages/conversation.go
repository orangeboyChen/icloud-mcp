package messages

import (
	"strings"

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
