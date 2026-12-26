package huginn

import (
	"net/url"
	"slices"
)

type Config struct {
	Memory Memory
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())))
}

func (c Config) Validate() error {
	return c.Memory.Validate()
}
