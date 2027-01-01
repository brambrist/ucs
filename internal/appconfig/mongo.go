package appconfig

import (
	"errors"
	"net/url"
	"strings"
)

// MongoCredentials are supplied separately from non-secret YAML settings.
type MongoCredentials struct {
	Username string
	Password string
}

// MongoURI adds credentials and replica-set selection to a credential-free base.
func MongoURI(base string, credentials MongoCredentials, replicaSet string) (string, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return "", errors.New("invalid MongoDB URI")
	}

	if parsed.Scheme != "mongodb" && parsed.Scheme != "mongodb+srv" {
		return "", errors.New("invalid MongoDB URI scheme")
	}

	if parsed.Hostname() == "" || parsed.Fragment != "" {
		return "", errors.New("invalid MongoDB URI host")
	}

	if parsed.User != nil {
		return "", errors.New("invalid MongoDB URI user info")
	}

	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return "", errors.New("invalid MongoDB URI query")
	}

	if credentials.Username == "" || credentials.Password == "" || replicaSet == "" {
		return "", errors.New("MongoDB credentials and replica set are required")
	}

	for key := range query {
		if strings.EqualFold(key, "replicaSet") {
			query.Del(key)
		}
	}

	parsed.User = url.UserPassword(credentials.Username, credentials.Password)

	query.Set("replicaSet", replicaSet)

	if parsed.Path == "" {
		parsed.Path = "/"
	}

	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}
