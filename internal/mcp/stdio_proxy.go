package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RunStdioProxy bridges newline-delimited JSON-RPC over stdio (in -> out)
// to the daemon's Streamable HTTP /mcp endpoint using Authorization: Bearer <bearerToken>.
// Designed for `harness mcp-stdio` on stdio-only CLI backends.
func RunStdioProxy(ctx context.Context, endpointURL, bearerToken string, in io.Reader, out io.Writer) error {
	if strings.TrimSpace(endpointURL) == "" {
		return fmt.Errorf("endpointURL is required")
	}
	if strings.TrimSpace(bearerToken) == "" {
		return fmt.Errorf("bearerToken is required")
	}

	client := &http.Client{Timeout: 5 * time.Minute}
	reader := bufio.NewReader(in)
	var writeMu sync.Mutex

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if err := forwardOneStdioMessage(ctx, client, endpointURL, bearerToken, trimmed, out, &writeMu); err != nil {
					if errors.Is(err, context.Canceled) {
						return err
					}
					return err
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func forwardOneStdioMessage(
	ctx context.Context,
	client *http.Client,
	endpointURL, bearerToken string,
	payload []byte,
	out io.Writer,
	writeMu *sync.Mutex,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearerToken)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post to /mcp: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read /mcp response: %w", err)
	}

	// Notifications return 202 Accepted with empty body; write nothing to stdout.
	if resp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(respBody)) == 0 {
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/mcp returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	compact := bytes.TrimSpace(respBody)
	// Flatten multi-line JSON if any so stdio framing stays strictly 1 JSON object per line.
	compact = bytes.ReplaceAll(compact, []byte("\r\n"), []byte(" "))
	compact = bytes.ReplaceAll(compact, []byte("\n"), []byte(" "))
	compact = append(compact, '\n')

	writeMu.Lock()
	_, wErr := out.Write(compact)
	writeMu.Unlock()
	return wErr
}
