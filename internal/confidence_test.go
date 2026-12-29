package internal

import (
	"encoding/json"
	"testing"
)

func TestExtractConfidence(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantConf float64
		wantCls  string
	}{
		{"both keys", `{"_confidence":0.82,"_classification":"billing","x":1}`, 0.82, "billing"},
		{"missing keys", `{"x":1}`, 0, ""},
		{"wrong type is ignored", `{"_confidence":"0.9","_classification":5}`, 0, ""},
		{"not json", `plain text`, 0, ""},
		{"json array", `[1,2]`, 0, ""},
		{"empty", ``, 0, ""},
	}
	for _, c := range cases {
		conf, cls := ExtractConfidence(json.RawMessage(c.in))
		if conf != c.wantConf || cls != c.wantCls {
			t.Errorf("%s: got (%v, %q), want (%v, %q)", c.name, conf, cls, c.wantConf, c.wantCls)
		}
	}
}

func TestRouteByConfidenceDefaultThresholds(t *testing.T) {
	cases := []struct {
		conf float64
		want ReviewLevel
	}{
		{1.0, ReviewAutoApprove},
		{0.9, ReviewAutoApprove},
		{0.8999, ReviewQuick},
		{0.7, ReviewQuick},
		{0.6999, ReviewFull},
		{0.4, ReviewFull},
		{0.3999, ReviewFlagged},
		{0, ReviewFlagged},
		{-1, ReviewFlagged},
	}
	for _, c := range cases {
		if got := RouteByConfidence(c.conf, nil); got != c.want {
			t.Errorf("conf %v: %s, want %s", c.conf, got, c.want)
		}
	}
}

func TestRouteByConfidenceCustomThresholds(t *testing.T) {
	th := &ConfidenceConfig{AutoApprove: 0.5, QuickReview: 0.3, FullReview: 0.1}
	for conf, want := range map[float64]ReviewLevel{
		0.5: ReviewAutoApprove, 0.49: ReviewQuick, 0.3: ReviewQuick, 0.29: ReviewFull, 0.1: ReviewFull, 0.09: ReviewFlagged,
	} {
		if got := RouteByConfidence(conf, th); got != want {
			t.Errorf("conf %v: %s, want %s", conf, got, want)
		}
	}
}

func TestRouteByConfidencePartialThresholdsFallBackToDefaults(t *testing.T) {
	th := &ConfidenceConfig{AutoApprove: 0.95} // quick/full unset => 0.7 / 0.4
	if got := RouteByConfidence(0.92, th); got != ReviewQuick {
		t.Errorf("0.92 with auto=0.95: %s, want quick_review", got)
	}
	if got := RouteByConfidence(0.5, th); got != ReviewFull {
		t.Errorf("0.5: %s, want full_review", got)
	}
}

func TestRouteByConfidenceBypassReviewWinsOverEverything(t *testing.T) {
	if got := RouteByConfidence(0, &ConfidenceConfig{BypassReview: true}); got != ReviewAutoApprove {
		t.Errorf("bypass: %s", got)
	}
}

func TestStripConfidenceKeys(t *testing.T) {
	got := StripConfidenceKeys(json.RawMessage(`{"_confidence":0.9,"_classification":"a","_priority":"high","keep":1}`))
	if string(got) != `{"keep":1}` {
		t.Errorf("got %s", got)
	}
	// Non-object output is returned untouched.
	if got := StripConfidenceKeys(json.RawMessage(`not json`)); string(got) != `not json` {
		t.Errorf("non-json: %s", got)
	}
	if got := StripConfidenceKeys(nil); len(got) != 0 {
		t.Errorf("nil: %s", got)
	}
}
