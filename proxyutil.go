package main

import "net/url"

// redactProxyURL hides the password of a proxy URL so it can be logged safely.
func redactProxyURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid proxy url>"
	}
	return parsed.Redacted()
}
