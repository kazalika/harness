package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxToolOutputBytes caps any single tool call output stored in StreamEvent.ToolResult,
// events.jsonl, and SSE frames (24 KiB per tool call).
const MaxToolOutputBytes = 24 * 1024

// TruncateToolOutput applies UTF-8-safe head+tail truncation so the returned string
// never exceeds maxBytes. Approximately 2/3 of the budget is kept for the head and
// 1/3 for the tail, joined by a clear omission marker.
func TruncateToolOutput(raw string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = MaxToolOutputBytes
	}
	if len(raw) <= maxBytes {
		return raw, false
	}

	// Conservative separator length upper bound based on len(raw).
	sepMaxLen := len(fmt.Sprintf("\n... [обрезано %d байт] ...\n", len(raw)))
	if maxBytes <= sepMaxLen+16 {
		return truncateUTF8Prefix(raw, maxBytes), true
	}

	avail := maxBytes - sepMaxLen
	headBudget := (avail * 2) / 3
	tailBudget := avail - headBudget

	headEnd := clampUTF8End(raw, headBudget)
	tailStart := clampUTF8Start(raw, len(raw)-tailBudget)
	if tailStart <= headEnd {
		return raw, false
	}

	omitted := tailStart - headEnd
	sep := fmt.Sprintf("\n... [обрезано %d байт] ...\n", omitted)

	var sb strings.Builder
	sb.Grow(headEnd + len(sep) + (len(raw) - tailStart))
	sb.WriteString(raw[:headEnd])
	sb.WriteString(sep)
	sb.WriteString(raw[tailStart:])
	return sb.String(), true
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	return s[:clampUTF8End(s, maxBytes)]
}

// clampUTF8End returns the largest byte index <= limit that does not split a UTF-8 rune.
func clampUTF8End(s string, limit int) int {
	if limit <= 0 {
		return 0
	}
	if limit >= len(s) {
		return len(s)
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	// If the rune starting at i extends past limit, exclude it.
	if i < len(s) {
		_, size := utf8.DecodeRuneInString(s[i:])
		if i+size > limit {
			return i
		}
	}
	return i
}

// clampUTF8Start returns the smallest byte index >= start that starts a valid UTF-8 rune.
func clampUTF8Start(s string, start int) int {
	if start <= 0 {
		return 0
	}
	if start >= len(s) {
		return len(s)
	}
	i := start
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

func copyIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func buildToolOutputChunk(output, stream string, exitCode *int) *ToolOutputChunk {
	if output == "" && exitCode == nil {
		return nil
	}
	out, truncated := TruncateToolOutput(output, MaxToolOutputBytes)
	if stream == "" && out != "" {
		stream = "combined"
	}
	return &ToolOutputChunk{
		Output:    out,
		Stream:    stream,
		ExitCode:  copyIntPtr(exitCode),
		Truncated: truncated,
	}
}

func isEmptyJSONValue(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullBytes)
}

func extractAgyToolResult(content, rawOutput []byte, status string) *ToolOutputChunk {
	var output, stream string
	var exitCode *int

	if !isEmptyJSONValue(rawOutput) {
		output, stream, exitCode = parseStructuredOutput(rawOutput)
	}
	if !isEmptyJSONValue(content) {
		cOut, cStream, cExit := parseACPContentBlocks(content)
		if output == "" && cOut != "" {
			output = cOut
			if stream == "" {
				stream = cStream
			}
		}
		if exitCode == nil && cExit != nil {
			exitCode = cExit
		}
	}

	if output == "" && exitCode == nil {
		return nil
	}
	if stream == "" && strings.EqualFold(strings.TrimSpace(status), "failed") {
		stream = "stderr"
	}
	return buildToolOutputChunk(output, stream, exitCode)
}

const maxToolOutputParseDepth = 8

func parseStructuredOutput(raw []byte) (output, stream string, exitCode *int) {
	return parseStructuredOutputDepth(raw, 0)
}

func parseStructuredOutputDepth(raw []byte, depth int) (output, stream string, exitCode *int) {
	if depth >= maxToolOutputParseDepth {
		return "", "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullBytes) {
		return "", "", nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, "stdout", nil
		}
	case '[':
		return parseACPContentBlocksDepth(trimmed, depth+1)
	case '{':
		var obj struct {
			Stdout        string          `json:"stdout"`
			Stderr        string          `json:"stderr"`
			Output        string          `json:"output"`
			Combined      string          `json:"combined"`
			Text          string          `json:"text"`
			Message       string          `json:"message"`
			Result        json.RawMessage `json:"result"`
			Error         json.RawMessage `json:"error"`
			Content       json.RawMessage `json:"content"`
			ExitCodeCamel *int            `json:"exitCode"`
			ExitCodeSnake *int            `json:"exit_code"`
		}
		if json.Unmarshal(trimmed, &obj) != nil {
			return "", "", nil
		}
		if obj.ExitCodeCamel != nil {
			exitCode = obj.ExitCodeCamel
		} else if obj.ExitCodeSnake != nil {
			exitCode = obj.ExitCodeSnake
		}

		if obj.Stdout != "" || obj.Stderr != "" {
			switch {
			case obj.Stdout != "" && obj.Stderr != "":
				return joinOutputParts(obj.Stdout, obj.Stderr), "combined", exitCode
			case obj.Stderr != "":
				return obj.Stderr, "stderr", exitCode
			default:
				return obj.Stdout, "stdout", exitCode
			}
		}
		if obj.Combined != "" {
			return obj.Combined, "combined", exitCode
		}
		if obj.Output != "" {
			return obj.Output, "combined", exitCode
		}
		if obj.Text != "" {
			return obj.Text, "stdout", exitCode
		}
		if !isEmptyJSONValue(obj.Content) {
			if cOut, cStream, cExit := parseACPContentBlocksDepth(obj.Content, depth+1); cOut != "" || cExit != nil {
				if exitCode == nil {
					exitCode = cExit
				}
				return cOut, cStream, exitCode
			}
		}
		if !isEmptyJSONValue(obj.Result) {
			if rOut, rStream, rExit := parseStructuredOutputDepth(obj.Result, depth+1); rOut != "" || rExit != nil {
				if exitCode == nil {
					exitCode = rExit
				}
				return rOut, rStream, exitCode
			}
		}
		if errText := extractErrorText(obj.Error); errText != "" {
			return errText, "stderr", exitCode
		}
		if obj.Message != "" {
			return obj.Message, "stdout", exitCode
		}
		// Preserve arbitrary non-empty structured JSON payload (unless it only held exit_code/empty object).
		if exitCode == nil && !bytes.Equal(trimmed, []byte("{}")) {
			return compactJSONString(trimmed), "stdout", nil
		}
		return "", "", exitCode
	}
	return "", "", nil
}

func parseACPContentBlocks(raw []byte) (output, stream string, exitCode *int) {
	return parseACPContentBlocksDepth(raw, 0)
}

func parseACPContentBlocksDepth(raw []byte, depth int) (output, stream string, exitCode *int) {
	if depth >= maxToolOutputParseDepth {
		return "", "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullBytes) {
		return "", "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s, "stdout", nil
		}
		return "", "", nil
	}
	if trimmed[0] == '{' {
		var block struct {
			Type          string          `json:"type"`
			Text          string          `json:"text"`
			Output        string          `json:"output"`
			Stdout        string          `json:"stdout"`
			Stderr        string          `json:"stderr"`
			Content       json.RawMessage `json:"content"`
			ExitCodeCamel *int            `json:"exitCode"`
			ExitCodeSnake *int            `json:"exit_code"`
		}
		if json.Unmarshal(trimmed, &block) != nil {
			return "", "", nil
		}
		if block.ExitCodeCamel != nil {
			exitCode = block.ExitCodeCamel
		} else if block.ExitCodeSnake != nil {
			exitCode = block.ExitCodeSnake
		}
		if block.Text != "" {
			return block.Text, "stdout", exitCode
		}
		if block.Stdout != "" || block.Stderr != "" {
			if block.Stdout != "" && block.Stderr != "" {
				return joinOutputParts(block.Stdout, block.Stderr), "combined", exitCode
			}
			if block.Stderr != "" {
				return block.Stderr, "stderr", exitCode
			}
			return block.Stdout, "stdout", exitCode
		}
		if block.Output != "" {
			return block.Output, "combined", exitCode
		}
		if !isEmptyJSONValue(block.Content) {
			cOut, cStream, cExit := parseACPContentBlocksDepth(block.Content, depth+1)
			if exitCode == nil {
				exitCode = cExit
			}
			return cOut, cStream, exitCode
		}
		return "", "", exitCode
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) != nil {
			return "", "", nil
		}
		var parts []string
		for _, item := range items {
			pOut, pStream, pExit := parseACPContentBlocksDepth(item, depth+1)
			if exitCode == nil && pExit != nil {
				exitCode = pExit
			}
			if pOut != "" {
				parts = append(parts, pOut)
				if stream == "" {
					stream = pStream
				} else if pStream != "" && stream != pStream {
					stream = "combined"
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n"), stream, exitCode
		}
		return "", "", exitCode
	}
	return "", "", nil
}

func extractCodexToolResult(item *codexJSONLItem) *ToolOutputChunk {
	if item == nil {
		return nil
	}
	switch item.Type {
	case "command_execution":
		out := item.AggregatedOutput
		if out == "" {
			out = item.Output
		}
		errText := extractErrorText(item.Error)
		stream := "combined"
		if out == "" && errText != "" {
			out = errText
			stream = "stderr"
		} else if out != "" && errText != "" && !strings.Contains(out, errText) {
			out = joinOutputParts(out, errText)
		}
		return buildToolOutputChunk(out, stream, item.ExitCode)

	case "mcp_tool_call", "tool_call", "dynamic_tool_call":
		resOut, resStream, resExit := parseStructuredOutput(item.Result)
		if resOut == "" && item.AggregatedOutput != "" {
			resOut = item.AggregatedOutput
			resStream = "combined"
		} else if resOut == "" && item.Output != "" {
			resOut = item.Output
			resStream = "combined"
		}
		errText := extractErrorText(item.Error)
		exitCode := item.ExitCode
		if exitCode == nil {
			exitCode = resExit
		}
		switch {
		case resOut != "" && errText != "":
			return buildToolOutputChunk(joinOutputParts(resOut, errText), "combined", exitCode)
		case errText != "":
			return buildToolOutputChunk(errText, "stderr", exitCode)
		default:
			return buildToolOutputChunk(resOut, resStream, exitCode)
		}
	default:
		return nil
	}
}

func extractErrorText(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, jsonNullBytes) {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	case '{':
		var obj struct {
			Message string `json:"message"`
			Error   string `json:"error"`
			Text    string `json:"text"`
		}
		if json.Unmarshal(trimmed, &obj) == nil {
			if obj.Message != "" {
				return obj.Message
			}
			if obj.Error != "" {
				return obj.Error
			}
			if obj.Text != "" {
				return obj.Text
			}
		}
		if !bytes.Equal(trimmed, []byte("{}")) {
			return compactJSONString(trimmed)
		}
	default:
		return string(trimmed)
	}
	return ""
}

func joinOutputParts(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if strings.HasSuffix(a, "\n") {
		return a + b
	}
	return a + "\n" + b
}

func compactJSONString(raw []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return buf.String()
	}
	return string(raw)
}
