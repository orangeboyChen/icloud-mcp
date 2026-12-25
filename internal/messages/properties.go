package messages

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"sort"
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

// Treat the projection as untrusted text. Never open a link or use a message link
// as a conversation ID. Only the Messages open action can supply a group key.
func groupKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "sms" || u.Host != "open" || u.User != nil || u.Path != "" {
		return ""
	}
	values, err := url.ParseQuery(strings.ReplaceAll(u.RawQuery, "+", "%2B"))
	if err != nil || len(values["groupid"]) != 1 {
		return ""
	}
	id := strings.TrimSpace(values.Get("groupid"))
	if id == "" {
		return ""
	}
	return "group_" + digest([]byte(id))
}

func conversationKey(props map[string]any) string {
	conversation, _ := props["conversation"].(map[string]any)
	if guid, _ := conversation["conversationGUID"].(string); strings.TrimSpace(guid) != "" {
		return guid
	}
	raw, _ := props["conversationURL"].(string)
	if id := groupKey(raw); id != "" {
		return id
	}
	return participantKey(props, false)
}

// The former local ID included the mutable label even when peers were available.
// Reproduce it only for recognizing rows written by that exporter.
func participantKey(props map[string]any, legacy bool) string {
	conversation, _ := props["conversation"].(map[string]any)
	var label string
	for _, key := range []string{"conversationName", "displayName"} {
		name, _ := conversation[key].(string)
		if label = strings.TrimSpace(name); label != "" {
			break
		}
	}
	members, _ := props["recipients"].([]any)
	peers := make([]string, 0, len(members))
	for _, entry := range members {
		person, _ := entry.(map[string]any)
		var handles []string
		for _, key := range []string{"phones", "emails"} {
			raw, _ := person[key].(string)
			for _, line := range strings.Split(raw, "\n") {
				if value := strings.TrimSpace(line); value != "" {
					handles = append(handles, key+":"+value)
				}
			}
		}
		if len(handles) == 0 {
			if name, _ := person["display"].(string); strings.TrimSpace(name) != "" {
				handles = append(handles, "display:"+strings.TrimSpace(name))
			}
		}
		if len(handles) > 0 {
			sort.Strings(handles)
			peers = append(peers, strings.Join(handles, "\n"))
		}
	}
	if label == "" && len(peers) == 0 {
		return ""
	}
	sort.Strings(peers)
	if !legacy && len(peers) > 0 {
		label = ""
	}
	data, _ := json.Marshal([]any{label, peers})
	return "local_" + digest(data)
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
		f.ConversationID = conversationKey(f.Properties)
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
