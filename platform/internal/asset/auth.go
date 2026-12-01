package asset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"asset-platform/internal/iam"
	"asset-platform/internal/servicekit"
)

type Authorizer interface {
	Authorize(context.Context, string, string) (iam.AuthorizationContext, error)
}

type IAMAuthorizer struct {
	endpoint string
	client   *http.Client
}

func NewIAMAuthorizer(rawURL string, observation ...*servicekit.Metrics) (*IAMAuthorizer, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid IAM service URL")
	}
	var metrics *servicekit.Metrics
	if len(observation) > 0 {
		metrics = observation[0]
	}
	transport := iamAuthorizeTransport()
	return &IAMAuthorizer{
		endpoint: strings.TrimRight(parsed.String(), "/") + "/api/v1/auth/authorize",
		client:   &http.Client{Timeout: 5 * time.Second, Transport: servicekit.ObservedTransport(transport, metrics, "iam_authorize")},
	}, nil
}

func iamAuthorizeTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConns = 128
		cloned.MaxIdleConnsPerHost = 64
		// Evict idle sockets before HAProxy's 10s http-keep-alive timeout closes them mid-POST.
		cloned.IdleConnTimeout = 5 * time.Second
		return cloned
	}
	return &http.Transport{
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     5 * time.Second,
	}
}

func (a *IAMAuthorizer) Authorize(
	ctx context.Context, authorizationHeader, action string,
) (iam.AuthorizationContext, error) {
	body, _ := json.Marshal(map[string]string{"action": action})
	var response *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var request *http.Request
		request, err = http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(body))
		if err != nil {
			return iam.AuthorizationContext{}, err
		}
		request.Header.Set("Authorization", authorizationHeader)
		request.Header.Set("Content-Type", "application/json")
		if requestID := servicekit.RequestID(ctx); requestID != "" {
			request.Header.Set("X-Request-ID", requestID)
		}
		response, err = a.client.Do(request)
		if err == nil || attempt == 1 || ctx.Err() != nil || !isRetryableAuthTransportError(err) {
			break
		}
	}
	if err != nil {
		return iam.AuthorizationContext{}, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, response.Body)
		return iam.AuthorizationContext{}, iam.ErrUnauthorized
	}
	if response.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, response.Body)
		return iam.AuthorizationContext{}, ErrForbidden
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return iam.AuthorizationContext{}, fmt.Errorf("IAM authorization returned status %d", response.StatusCode)
	}
	var result iam.AuthorizationContext
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return iam.AuthorizationContext{}, err
	}
	return result, nil
}

func isRetryableAuthTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "server closed idle connection") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "broken pipe")
}
