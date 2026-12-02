package cell

import (
	"encoding/json"
	"fmt"
)

// AppSpecJSON is the spec of an App file in JSON, or the document itself
// when it is a bare spec. A field beside spec, by a slip of indentation, is
// refused: it would drop, an access rule too. An exported App's status goes.
func AppSpecJSON(js []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(js, &top); err != nil {
		return nil, err
	}
	spec, ok := top["spec"]
	if !ok {
		return js, nil
	}
	for k := range top {
		if k != "apiVersion" && k != "kind" && k != "metadata" && k != "spec" && k != "status" {
			return nil, fmt.Errorf("%s is outside spec: indent it under spec", k)
		}
	}
	return spec, nil
}
