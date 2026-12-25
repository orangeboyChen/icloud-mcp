package messages

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Only the fixed projection keys below may be named in a rejection.
type invalidFlag string

func (key invalidFlag) Error() string { return "properties." + string(key) }

// Shortcuts projects dictionaries through Text. Keep nested values as JSON,
// including future keys, without accepting arbitrary objects as core fields.
func metadata(raw []byte) (map[string]any, error) {
	if len(raw) == 0 || len(raw) > 64<<10 {
		return nil, errInvalid
	}
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil, errInvalid
		}
		if text == "" {
			return nil, nil
		}
		raw = []byte(text)
	}
	var props map[string]any
	if decodeStrict(raw, &props) != nil {
		return nil, errInvalid
	}
	if props == nil {
		return nil, nil
	}
	for _, key := range []string{"attachments", "audioMessage", "customAttachments", "links", "locations", "recipients", "attributes", "conversationAttributes"} {
		if value, ok := props[key].(string); ok {
			var list []any
			dec := json.NewDecoder(strings.NewReader(value))
			for {
				var element any
				err := dec.Decode(&element)
				if err == io.EOF {
					break
				}
				if err != nil {
					return nil, errInvalid
				}
				list = append(list, element)
			}
			props[key] = list
		}
		if v := props[key]; v != nil {
			if _, ok := v.([]any); !ok {
				return nil, errInvalid
			}
		}
	}
	for _, key := range []string{"isRead", "conversationIsRead", "hasAudio"} {
		switch props[key] {
		case "true", "1", "Yes", "是":
			props[key] = true
		case "false", "0", "No", "否":
			props[key] = false
		case "", nil:
			props[key] = nil
		default:
			if _, ok := props[key].(bool); !ok {
				return nil, invalidFlag(key)
			}
		}
	}
	for _, key := range []string{"author", "conversation", "referencedMessage"} {
		if props[key] != nil {
			if _, ok := props[key].(map[string]any); !ok {
				return nil, errInvalid
			}
		}
	}
	if !bounded(props, 0) {
		return nil, errInvalid
	}
	return props, nil
}

func bounded(value any, depth int) bool {
	if depth > 6 {
		return false
	}
	switch v := value.(type) {
	case map[string]any:
		if len(v) > 64 {
			return false
		}
		for k, x := range v {
			if len(k) == 0 || len(k) > 96 || strings.ContainsRune(k, 0) || !bounded(x, depth+1) {
				return false
			}
		}
	case []any:
		if len(v) > 128 {
			return false
		}
		for _, x := range v {
			if !bounded(x, depth+1) {
				return false
			}
		}
	case string:
		return len(v) <= 8192 && !strings.ContainsRune(v, 0) && !strings.HasPrefix(v, "data:")
	}
	return true
}

func project(f *Fields) error {
	if f.Properties == nil {
		return nil
	}
	for _, key := range []string{"GUID", "transferGUID", "service", "subject", "messageType", "notificationIdentifier", "referencedGUID"} {
		if v := f.Properties[key]; v != nil {
			if _, ok := v.(string); !ok {
				return errors.New("property_type")
			}
		}
	}
	if f.ConversationID == "" {
		if conversation, ok := f.Properties["conversation"].(map[string]any); ok {
			f.ConversationID, _ = conversation["conversationGUID"].(string)
		}
	}
	if f.SourceID == "" {
		f.SourceID, _ = f.Properties["GUID"].(string)
	}
	if f.Service == "" {
		switch f.Properties["service"] {
		case "mms", "MMS":
			f.Service = "MMS"
		case "sms", "SMS":
			f.Service = "SMS"
		case "rcs", "RCS":
			f.Service = "RCS"
		case "iMessage":
			f.Service = "iMessage"
		}
	}
	return nil
}

// Include media projections in textless fallback IDs, excluding mutable read state.
func mediaIdentity(props map[string]any) map[string]any {
	files := map[string]any{}
	for _, key := range []string{"attachments", "customAttachments", "audioMessage", "links", "locations"} {
		if items, ok := props[key].([]any); ok && len(items) > 0 {
			files[key] = items
		}
	}
	return files
}
