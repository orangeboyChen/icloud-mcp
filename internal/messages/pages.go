package messages

import (
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// page holds normalized records outside the visible timeline until the last POST.
// The checkpoint row serializes writers, including retries and competing scans.
type page struct {
	Scan      string `gorm:"primaryKey"`
	Position  int    `gorm:"primaryKey;autoIncrement:false"`
	Total     int
	Size      int
	Data      []byte
	CreatedAt time.Time `gorm:"index"`
}

func stage(tx *gorm.DB, token string, rows []Message, end, total int, result *receipt, commit func([]Message) error) error {
	scan := digest([]byte(token))
	if err := tx.Where("created_at < ?", time.Now().Add(-24*time.Hour)).Delete(&page{}).Error; err != nil {
		return err
	}
	var last page
	if err := tx.Select("position", "total").Where("scan = ?", scan).Order(clause.OrderByColumn{Column: clause.Column{Name: "position"}, Desc: true}).Limit(1).Find(&last).Error; err != nil {
		return err
	}
	if last.Position != end-result.Parsed || (last.Total != 0 && last.Total != total) {
		return invalid("page_sequence", 0)
	}
	if end < total {
		data, _ := json.Marshal(rows)
		return tx.Create(&page{Scan: scan, Position: end, Size: result.Parsed, Total: total, Data: data}).Error
	}
	// Stream one page at a time. All writes are still inside the final transaction.
	sizeOfTail := result.Parsed
	for result.Parsed < total {
		var part page
		if err := tx.Where("scan = ?", scan).Order(clause.OrderByColumn{Column: clause.Column{Name: "position"}}).First(&part).Error; err != nil {
			return err
		}
		var items []Message
		if part.Position != result.Parsed-sizeOfTail+part.Size {
			return invalid("page_expired", 0)
		}
		if err := json.Unmarshal(part.Data, &items); err != nil {
			return err
		}
		if err := commit(items); err != nil {
			return err
		}
		result.measure(items)
		result.Parsed += part.Size
		result.Received += len(items)
		result.Ignored += part.Size - len(items)
		if err := tx.Delete(&part).Error; err != nil {
			return err
		}
	}
	return nil
}
