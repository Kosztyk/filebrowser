package files

import (
	"encoding/json"
	"strconv"
)

// Nanosecond modification times exceed JavaScript's exact integer range. Keep
// the guard exact across browser JSON round trips; accept old numeric journal
// and API records for compatibility with previous versions and clients.
type versionFields FileVersion

func (v FileVersion) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		versionFields
		Modified string
	}{versionFields(v), strconv.FormatInt(v.Modified, 10)})
}
func (v *FileVersion) UnmarshalJSON(data []byte) error {
	*v = FileVersion{}
	raw := struct {
		*versionFields
		Modified json.RawMessage
	}{versionFields: (*versionFields)(v)}
	if e := json.Unmarshal(data, &raw); e != nil {
		return e
	}
	if len(raw.Modified) == 0 || string(raw.Modified) == "null" {
		return nil
	}
	value := string(raw.Modified)
	if value[0] == '"' {
		if e := json.Unmarshal(raw.Modified, &value); e != nil {
			return e
		}
	}
	modified, e := strconv.ParseInt(value, 10, 64)
	if e != nil {
		return e
	}
	v.Modified = modified
	return nil
}
