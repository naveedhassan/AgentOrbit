package internal

import (
	"encoding/json"
)

func ExtractConfidence(output json.RawMessage) (float64, string) {
	if len(output) == 0 {
		return 0, ""
	}
	var data map[string]interface{}
	if err := json.Unmarshal(output, &data); err != nil {
		return 0, ""
	}
	confidence, _ := data["_confidence"].(float64)
	classification, _ := data["_classification"].(string)
	return confidence, classification
}

func RouteByConfidence(confidence float64, thresholds *ConfidenceConfig) ReviewLevel {
	if thresholds != nil && thresholds.BypassReview {
		return ReviewAutoApprove
	}

	autoThresh := 0.9
	quickThresh := 0.7
	fullThresh := 0.4

	if thresholds != nil {
		if thresholds.AutoApprove > 0 {
			autoThresh = thresholds.AutoApprove
		}
		if thresholds.QuickReview > 0 {
			quickThresh = thresholds.QuickReview
		}
		if thresholds.FullReview > 0 {
			fullThresh = thresholds.FullReview
		}
	}

	if confidence >= autoThresh {
		return ReviewAutoApprove
	}
	if confidence >= quickThresh {
		return ReviewQuick
	}
	if confidence >= fullThresh {
		return ReviewFull
	}
	return ReviewFlagged
}

func StripConfidenceKeys(output json.RawMessage) json.RawMessage {
	if len(output) == 0 {
		return output
	}
	var data map[string]interface{}
	if err := json.Unmarshal(output, &data); err != nil {
		return output
	}
	delete(data, "_confidence")
	delete(data, "_classification")
	delete(data, "_priority")
	result, _ := json.Marshal(data)
	return result
}
