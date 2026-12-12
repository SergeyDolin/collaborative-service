package model

import (
	"encoding/json"
	"strings"
)

// ProcessingInfo describes the actual solution, independently of requested settings.
// It is stored as a POS comment together with the result, including downloaded files.
type ProcessingInfo struct {
	Method   string   `json:"method"`
	Products string   `json:"products"`
	Warning  string   `json:"warning"`
	Attempts []string `json:"attempts,omitempty"`
}

const ProcessingInfoPrefix = "% processing_info: "

func ParseProcessingInfo(raw string) *ProcessingInfo {
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, ProcessingInfoPrefix) {
			var info ProcessingInfo
			if json.Unmarshal([]byte(strings.TrimPrefix(line, ProcessingInfoPrefix)), &info) == nil {
				return &info
			}
			return nil
		}
	}
	return nil
}
