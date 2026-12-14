// Package oauthbrowser drives explicit browser consent in offline OAuth fixtures.
package oauthbrowser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// Approve follows an authorization request, then submits its consent form with
// the same browser cookies. The caller owns the returned response body.
//
//nolint:gosec // G704: only test-owned httptest URLs are passed by the offline fixtures.
func Approve(client *http.Client, request *http.Request) (*http.Response, error) {
	browser := *client
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	browser.Jar = jar
	response, err := browser.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("consent page status: %d", response.StatusCode)
	}
	approve, err := ApprovalRequest(request.Context(), response.Request.URL, response.Body)
	if err != nil {
		return nil, err
	}
	return browser.Do(approve)
}

// ApprovalRequest builds the browser's approval of the consent page at page,
// whose HTML is body: a POST of the page's form, with its handle and
// decision=approve, to the form's action, carrying the page's Origin as a
// browser would. The caller sends it with the cookies that fetched the page.
func ApprovalRequest(ctx context.Context, page *url.URL, body io.Reader) (*http.Request, error) {
	var action, handle string
	var hasForm bool
	tokens := html.NewTokenizer(body)
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			if err := tokens.Err(); !errors.Is(err, io.EOF) {
				return nil, err
			}
			break
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		token := tokens.Token()
		attrs := make(map[string]string, len(token.Attr))
		for _, attr := range token.Attr {
			attrs[attr.Key] = attr.Val
		}
		switch {
		case token.Data == "form" && !hasForm:
			action, hasForm = attrs["action"]
		case token.Data == "input" && attrs["name"] == "handle":
			handle = attrs["value"]
		}
	}
	if !hasForm || handle == "" {
		return nil, fmt.Errorf("consent page %s has no form with an authorization handle", page.Path)
	}
	target, err := page.Parse(action)
	if err != nil {
		return nil, err
	}
	form := url.Values{"handle": {handle}, "decision": {"approve"}}
	approve, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	approve.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	approve.Header.Set("Origin", page.Scheme+"://"+page.Host)
	return approve, nil
}
