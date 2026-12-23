package gnmi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	gnmiLib "github.com/openconfig/gnmi/proto/gnmi"
	gnmiValue "github.com/openconfig/gnmi/value"
)

type updateField struct {
	path  *pathInfo
	value any
}

func newFieldsFromUpdate(path *pathInfo, update *gnmiLib.Update) ([]updateField, error) {
	if update.Val == nil || update.Val.Value == nil {
		return []updateField{{path: path}}, nil
	}

	// Apply some special handling for special types
	switch v := update.Val.Value.(type) {
	case *gnmiLib.TypedValue_AsciiVal: // not handled in ToScalar
		return []updateField{{path, v.AsciiVal}}, nil
	case *gnmiLib.TypedValue_JsonVal: // requires special path handling
		return processJSON(path, v.JsonVal)
	case *gnmiLib.TypedValue_JsonIetfVal: // requires special path handling
		return processJSON(path, v.JsonIetfVal)
	}

	// Convert the protobuf "oneof" data to a Golang type.
	value, err := gnmiValue.ToScalar(update.Val)
	if err != nil {
		return nil, err
	}
	return []updateField{{path, value}}, nil
}

func processJSON(path *pathInfo, data []byte) ([]updateField, error) {
	var nested any
	if err := json.Unmarshal(data, &nested); err != nil {
		return nil, fmt.Errorf("failed to parse JSON value: %w", err)
	}

	// Flatten the JSON data to get a key-value map
	entries := flatten(nested)

	// Create an update-field with the complete path for all entries
	fields := make([]updateField, 0, len(entries))
	for key, v := range entries {
		fields = append(fields, updateField{
			path:  path.appendSegments(strings.Split(key, "/")...),
			value: v,
		})
	}

	return fields, nil
}

func flatten(nested any) map[string]any {
	fields := make(map[string]any)

	switch n := nested.(type) {
	case map[string]any:
		for k, child := range n {
			for ck, cv := range flatten(child) {
				key := k
				if ck != "" {
					key += "/" + ck
				}
				fields[key] = cv
			}
		}
	case []any:
		for i, child := range n {
			k := strconv.Itoa(i)
			for ck, cv := range flatten(child) {
				key := k
				if ck != "" {
					key += "/" + ck
				}
				fields[key] = cv
			}
		}
	case nil:
		return nil
	default:
		return map[string]any{"": nested}
	}
	return fields
}
