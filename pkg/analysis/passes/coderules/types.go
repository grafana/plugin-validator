package coderules

import "encoding/json"

type SemgrepError struct {
	Message string `json:"message"`
	Path    string `json:"path"`
	// Type is a string, or an array whose first element is the type name.
	Type json.RawMessage `json:"type"`
}

func (e SemgrepError) isParseError() bool {
	var name string
	if json.Unmarshal(e.Type, &name) != nil {
		var parts []json.RawMessage
		if json.Unmarshal(e.Type, &parts) != nil || len(parts) == 0 ||
			json.Unmarshal(parts[0], &name) != nil {
			return false
		}
	}
	switch name {
	case "PartialParsing", "Syntax error", "Lexical error", "Other syntax error":
		return true
	}
	return false
}

type SemgrepResult struct {
	CheckID string `json:"check_id"`
	End     struct {
		Col    int `json:"col"`
		Line   int `json:"line"`
		Offset int `json:"offset"`
	} `json:"end"`
	Extra struct {
		IsIgnored bool   `json:"is_ignored"`
		Lines     string `json:"lines"`
		Message   string `json:"message"`
		Severity  string `json:"severity"`
	} `json:"extra"`
	Path  string `json:"path"`
	Start struct {
		Col    int `json:"col"`
		Line   int `json:"line"`
		Offset int `json:"offset"`
	} `json:"start"`
}

type SemgrepResults struct {
	Errors  []SemgrepError  `json:"errors"`
	Results []SemgrepResult `json:"results"`
	Version string          `json:"version"`
}
