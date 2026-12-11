package nextcloud

import (
	"encoding/json"
	"strconv"
)

// DecodeOCS validates the application-level status and decodes the data envelope.
func DecodeOCS(body []byte, out any) error {
	var payload struct {
		OCS struct {
			Meta struct {
				Status string          `json:"status"`
				Code   json.RawMessage `json:"statuscode"`
			} `json:"meta"`
			Data json.RawMessage `json:"data"`
		} `json:"ocs"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Unavailable
	}
	var code int
	if err := json.Unmarshal(payload.OCS.Meta.Code, &code); err != nil {
		var raw string
		if err := json.Unmarshal(payload.OCS.Meta.Code, &raw); err != nil {
			return Unavailable
		}
		code, _ = strconv.Atoi(raw)
	}
	if (code != 100 && code != 200) || payload.OCS.Meta.Status != "ok" {
		return statusError(code)
	}
	if len(payload.OCS.Data) == 0 || string(payload.OCS.Data) == "null" {
		return Unavailable
	}
	if err := json.Unmarshal(payload.OCS.Data, out); err != nil {
		return Unavailable
	}
	return nil
}
