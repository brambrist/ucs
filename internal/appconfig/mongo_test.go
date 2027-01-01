package appconfig

import (
	"net/url"
	"strings"
	"testing"
)

func TestMongoURI(t *testing.T) {
	t.Parallel()

	creds := MongoCredentials{Username: "us@er:/", Password: "p@ss:#?%+ /"} //nolint:gosec // synthetic URI escaping fixture
	for _, base := range []string{"mongodb://a:27017,b:27018/db?authSource=admin&replicaSet=old", "mongodb+srv://cluster.test?authSource=admin"} {
		uri, err := MongoURI(base, creds, "set+one &two")
		if err != nil {
			t.Fatal(err)
		}

		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}

		password, ok := parsed.User.Password()
		if !ok || password != creds.Password || parsed.User.Username() != creds.Username || parsed.Query().Get("authSource") != "admin" || parsed.Query().Get("replicaSet") != "set+one &two" || strings.Contains(uri, "p@ss") {
			t.Fatal("incorrect URI encoding")
		}
	}

	for _, base := range []string{"", "mongodb://", "mongodb://:27017", "http://host", "mongodb://user:secret@host", "mongodb://host?bad=%xx", "mongodb://host#fragment"} {
		uri, err := MongoURI(base, creds, "rs")
		if uri != "" || err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid input accepted or exposed")
		}
	}

	for _, bad := range []MongoCredentials{{}, {Username: "name"}, {Password: "pass"}} {
		if _, err := MongoURI("mongodb://host", bad, "rs"); err == nil {
			t.Error("accepted incomplete credentials")
		}
	}

	if _, err := MongoURI("mongodb://host", creds, ""); err == nil {
		t.Error("accepted empty replica set")
	}
}
