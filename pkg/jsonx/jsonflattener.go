package jsonx

import (
	"fmt"
)

type JSONFlattener struct {
	Fields map[string]any
}

// FlattenJSON flattens nested maps/interfaces into a fields map (ignoring bools and string)
func (f *JSONFlattener) FlattenJSON(
	fieldname string,
	v any) error {
	if f.Fields == nil {
		f.Fields = make(map[string]any)
	}

	return f.FullFlattenJSON(fieldname, v, false, false)
}

// FullFlattenJSON flattens nested maps/interfaces into a fields map (including bools and string)
func (f *JSONFlattener) FullFlattenJSON(
	fieldname string,
	v any,
	convertString bool,
	convertBool bool,
) error {
	if f.Fields == nil {
		f.Fields = make(map[string]any)
	}

	switch t := v.(type) {
	case map[string]any:
		for k, v := range t {
			fieldkey := k
			if fieldname != "" {
				fieldkey = fieldname + "_" + fieldkey
			}

			err := f.FullFlattenJSON(fieldkey, v, convertString, convertBool)
			if err != nil {
				return err
			}
		}
	case []any:
		// for i, v := range t {
		// 	fieldkey := strconv.Itoa(i)
		// 	if fieldname != "" {
		// 		fieldkey = fieldname + "_" + fieldkey
		// 	}
		// 	err := f.FullFlattenJSON(fieldkey, v, convertString, convertBool)
		// 	if err != nil {
		// 		return err
		// 	}
		// }
		return nil
	case float64:
		f.Fields[fieldname] = t
	case string:
		if !convertString {
			return nil
		}
		f.Fields[fieldname] = v.(string)
	case bool:
		if !convertBool {
			return nil
		}
		f.Fields[fieldname] = v.(bool)
	case nil:
		return nil
	default:
		return fmt.Errorf("JSON Flattener: got unexpected type %T with value %v (%s)",
			t, t, fieldname)
	}
	return nil
}
