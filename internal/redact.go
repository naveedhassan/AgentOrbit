package internal

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
)

type RedactConfig struct {
	StripFields    []string        `json:"strip_fields"`
	RedactPatterns []RedactPattern `json:"redact_patterns"`
}

type RedactPattern struct {
	Pattern     *regexp.Regexp `json:"-"`
	PatternStr  string         `json:"pattern"`
	Replacement string         `json:"replacement"`
}

type RedactionEngine struct {
	layer1Configs map[string]*RedactConfig
	layer2Config  *RedactConfig
}

func NewRedactionEngine(cfg *Config) *RedactionEngine {
	engine := &RedactionEngine{
		layer1Configs: make(map[string]*RedactConfig),
	}

	if cfg.RedactStripFields != "" || cfg.RedactPatterns != "" {
		engine.layer2Config = parseRedactConfig(cfg.RedactStripFields, cfg.RedactPatterns)
	}

	return engine
}

func (e *RedactionEngine) Layer1Config(service string) *RedactConfig {
	return e.layer1Configs[service]
}

func (e *RedactionEngine) SetLayer1Config(service string, config *RedactConfig) {
	e.layer1Configs[service] = config
}

func (e *RedactionEngine) Layer2Config() *RedactConfig {
	return e.layer2Config
}

func (e *RedactionEngine) RedactResponse(data []byte, config *RedactConfig) ([]byte, error) {
	return RedactJSON(data, config)
}

func (e *RedactionEngine) ModifyResponse(resp *http.Response, config *RedactConfig) error {
	if config == nil {
		return nil
	}

	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "json") && !strings.Contains(ct, "text") {
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	resp.Body.Close()

	modified, err := RedactJSON(body, config)
	if err != nil {
		bodyStr := string(body)
		modified = applyPatternsToRaw([]byte(bodyStr), config.RedactPatterns)
	}

	resp.Body = io.NopCloser(strings.NewReader(string(modified)))
	resp.ContentLength = int64(len(modified))
	resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(modified)))
	return nil
}

func RedactJSON(data []byte, config *RedactConfig) ([]byte, error) {
	var v interface{}
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	v = redactValue(v, config)
	return json.Marshal(v)
}

func redactValue(v interface{}, config *RedactConfig) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		for k, inner := range val {
			if config != nil {
				for _, field := range config.StripFields {
					if k == field {
						delete(val, k)
						continue
					}
				}
			}
			val[k] = redactValue(inner, config)
		}
		return val
	case []interface{}:
		for i, item := range val {
			val[i] = redactValue(item, config)
		}
		return val
	case string:
		if config != nil && len(config.RedactPatterns) > 0 {
			return applyPatternsToString(val, config.RedactPatterns)
		}
		return val
	default:
		return val
	}
}

func applyPatternsToString(s string, patterns []RedactPattern) string {
	for _, p := range patterns {
		if p.Pattern != nil {
			s = p.Pattern.ReplaceAllString(s, p.Replacement)
		}
	}
	return s
}

func applyPatternsToRaw(data []byte, patterns []RedactPattern) []byte {
	if len(patterns) == 0 {
		return data
	}
	s := string(data)
	for _, p := range patterns {
		if p.Pattern != nil {
			s = p.Pattern.ReplaceAllString(s, p.Replacement)
		}
	}
	return []byte(s)
}

func parseRedactConfig(stripFields, patternsStr string) *RedactConfig {
	cfg := &RedactConfig{}
	if stripFields != "" {
		for _, f := range strings.Split(stripFields, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				cfg.StripFields = append(cfg.StripFields, f)
			}
		}
	}
	if patternsStr != "" {
		for _, part := range strings.Split(patternsStr, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			p := RedactPattern{
				PatternStr:  part,
				Replacement: "****",
			}
			re, err := regexp.Compile(part)
			if err != nil {
				log.Printf("redact: invalid pattern %q: %v", part, err)
				continue
			}
			p.Pattern = re
			cfg.RedactPatterns = append(cfg.RedactPatterns, p)
		}
	}
	return cfg
}

func ValidateRedactPatterns(cfg *Config) error {
	if cfg.RedactPatterns == "" {
		return nil
	}
	for _, part := range strings.Split(cfg.RedactPatterns, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, err := regexp.Compile(part); err != nil {
			return fmt.Errorf("invalid redact pattern %q: %w", part, err)
		}
	}
	return nil
}
