package login

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"namespacelabs.dev/integrations/nsc/apienv"
)

var errGateway = errors.New("login gateway error")

type Client struct {
	Endpoint string
	Headers  http.Header
}

type Login struct {
	LoginURL string
	UserCode string

	client   Client
	id       string
	interval time.Duration
	expires  time.Time
}

type Result struct {
	TenantToken  string `json:"tenant_token"`
	TenantName   string `json:"tenant_name"`
	SessionToken string `json:"session_token"`
}

func (c Client) Start(ctx context.Context, tenantID string, duration time.Duration) (*Login, error) {
	if c.Endpoint == "" {
		c.Endpoint = apienv.IAMEndpoint()
	}
	req := struct {
		SupportedKinds      []string `json:"supported_kinds"`
		TenantID            string   `json:"tenant_id,omitempty"`
		SessionDurationSecs int64    `json:"session_duration_secs,omitempty"`
	}{[]string{"tenant"}, tenantID, int64(duration.Seconds())}
	var resp struct {
		LoginID             string `json:"login_id"`
		LoginURL            string `json:"login_url"`
		UserCode            string `json:"user_code"`
		Kind                string `json:"kind"`
		PollIntervalSeconds uint32 `json:"poll_interval_seconds"`
		ExpiresInSeconds    uint32 `json:"expires_in_seconds"`
	}
	if err := c.post(ctx, "StartLogin", req, &resp); err != nil {
		return nil, err
	}
	if resp.LoginID == "" || resp.LoginURL == "" || resp.Kind != "tenant" {
		return nil, errors.New("invalid tenant login response")
	}
	// Older servers omit the polling parameters and wait for approval themselves.
	if resp.PollIntervalSeconds == 0 {
		resp.PollIntervalSeconds = 2
	}
	if resp.ExpiresInSeconds == 0 {
		resp.ExpiresInSeconds = 300
	}
	return &Login{
		LoginURL: resp.LoginURL, UserCode: resp.UserCode,
		client: c, id: resp.LoginID,
		interval: time.Duration(resp.PollIntervalSeconds) * time.Second,
		expires:  time.Now().Add(time.Duration(resp.ExpiresInSeconds) * time.Second),
	}, nil
}

func (l *Login) Wait(ctx context.Context) (*Result, error) {
	expired := errors.New("login expired; please start a new login")
	ctx, cancel := context.WithDeadlineCause(ctx, l.expires, expired)
	defer cancel()
	req := struct {
		LoginID string `json:"login_id"`
		Mode    string `json:"mode"`
	}{l.id, "POLL"}
	backoff := l.interval
	for {
		var resp struct {
			Result
			Pending bool `json:"pending"`
		}
		err := l.client.post(ctx, "CompleteLogin", req, &resp)
		delay := l.interval
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			if !isRetryable(err) {
				return nil, err
			}
			delay = backoff
			backoff = min(backoff*2, 8*l.interval)
		case resp.Pending:
			backoff = l.interval
		default:
			if resp.SessionToken == "" && resp.TenantToken == "" {
				return nil, errors.New("missing login token")
			}
			return &resp.Result, nil
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(delay):
		}
	}
}

func isRetryable(err error) bool {
	var op *net.OpError
	return errors.Is(err, errGateway) ||
		errors.As(err, &op) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (c Client) post(ctx context.Context, method string, request, response any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint+"/nsl.signin.SigninService/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if c.Headers != nil {
		req.Header = c.Headers.Clone()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return json.NewDecoder(resp.Body).Decode(response)
	}
	var failure struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&failure)
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 524:
		// Connect also uses HTTP 504 for an expired login, which is terminal.
		if decodeErr != nil || failure.Code != "deadline_exceeded" {
			return fmt.Errorf("%w: %s", errGateway, resp.Status)
		}
	}
	return errors.New(cmp.Or(failure.Message, resp.Status))
}
