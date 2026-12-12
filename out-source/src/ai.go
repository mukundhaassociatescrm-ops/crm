package main

// AI assistant for GST filing (Claude, Anthropic Messages API).
//
// Used for: pre-filing checks (on top of the rule-based checks, which work without AI),
// GSTR-2B reconciliation suggestions, plain-language explanations of GSTN errors and the
// summary message to the client. The admin enters an Anthropic API key in Settings; data
// sent: the month's figures, invoice numbers / GSTINs / values needed for the question.
// No passwords or OTPs are ever sent.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const aiDefaultModel = "claude-sonnet-5-5"

var aiHTTP = &http.Client{Timeout: 120 * time.Second}

func (a *App) aiReady() bool {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.GSP.AIKeyEnc != "" && !a.st.GSP.AIOff
}

// aiAsk: one question; returns the text answer.
func (a *App) aiAsk(system, user string, maxTokens int) (string, error) {
	a.st.mu.RLock()
	ke, model, off := a.st.GSP.AIKeyEnc, firstNonEmpty(a.st.GSP.AIModel, aiDefaultModel), a.st.GSP.AIOff
	a.st.mu.RUnlock()
	if ke == "" || off {
		return "", errors.New("AI is not set up – admin: Settings › GST filing (GSP & AI) › AI key.")
	}
	key, err := openText(ke)
	if err != nil {
		return "", err
	}
	body := map[string]any{"model": model, "max_tokens": maxTokens, "system": system,
		"messages": []map[string]any{{"role": "user", "content": user}}}
	b, _ := json.Marshal(body)
	base := firstNonEmpty(os.Getenv("MB_AI_BASE"), "https://api.anthropic.com")
	req, _ := http.NewRequest("POST", base+"/v1/messages", bytes.NewReader(b))
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("content-type", "application/json")
	res, err := aiHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("AI not reachable: %s", trunc(err.Error(), 160))
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(raw, &out)
	if res.StatusCode >= 300 {
		msg := fmt.Sprintf("AI answered %d", res.StatusCode)
		if out.Error != nil {
			msg += ": " + out.Error.Message
		}
		return "", errors.New(msg)
	}
	var sb strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return strings.TrimSpace(sb.String()), nil
}

// aiJSON: ask for JSON and decode it into v.
func (a *App) aiJSON(system, user string, maxTokens int, v any) error {
	txt, err := a.aiAsk(system+"\nAnswer with JSON only – no text before or after it.", user, maxTokens)
	if err != nil {
		return err
	}
	i, j := strings.IndexAny(txt, "{["), strings.LastIndexAny(txt, "}]")
	if i < 0 || j < i {
		return errors.New("the AI answer was not in the expected form")
	}
	if err := json.Unmarshal([]byte(txt[i:j+1]), v); err != nil {
		return errors.New("the AI answer was not in the expected form")
	}
	return nil
}

const aiGSTSystem = `You are a senior GST practitioner in India assisting the staff of a tax consultancy (Mukundha Associates, Tiruppur, Tamil Nadu) who file GSTR-1 and GSTR-3B for their clients.
Be precise and practical. Cite the relevant section / rule / notification only when you are sure of it (CGST Act 2017, CGST Rules 2017, GSTN advisories). Amounts are in Indian rupees.
Never invent figures: use only the data given. If something cannot be decided from the data, say what must be checked.`
