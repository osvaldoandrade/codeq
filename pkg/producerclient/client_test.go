package producerclient

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestNewRefuses(t *testing.T) {
	own := &tls.Config{MinVersion: tls.VersionTLS12}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	source := func(context.Context, string) (string, error) { return "t", nil }
	for what, cfg := range map[string]Config{
		"no address":                    {Token: "t"},
		"addresses without a node":      {Addr: " , ", HTTPBaseURL: ",", Token: "t"},
		"no token":                      {Addr: "codeq:9092"},
		"an empty token":                {HTTPBaseURL: "https://codeq", Token: " \n"},
		"two tokens":                    {Addr: "codeq:9092", Token: "t", TokenSource: source},
		"TLS and plaintext":             {Addr: "codeq:9092", Token: "t", TLS: own, Insecure: true},
		"the path of the API in an URL": {HTTPBaseURL: "https://codeq/v1/codeq", Token: "t"},
		"an address in place of a URL":  {Addr: "codeq:9092", HTTPBaseURL: "codeq:8080", Token: "t"},
		"TLS to an http URL":            {Addr: "codeq:9092", HTTPBaseURL: "http://codeq", Token: "t", TLS: own},
		"plaintext to an https URL":     {HTTPBaseURL: "https://codeq", Token: "t", Insecure: true},
		"options for no stream":         {HTTPBaseURL: "https://codeq", Token: "t", DialOptions: plaintext},
		"a transport for no URL":        {Addr: "codeq:9092", Token: "t", HTTPTransport: http.DefaultTransport},
		"two settings of TLS":           {HTTPBaseURL: "https://codeq", Token: "t", TLS: own, HTTPTransport: http.DefaultTransport},
	} {
		c, err := New(cfg)
		if err == nil {
			_ = c.Close()
			t.Errorf("a client was made with %s", what)
		} else if !strings.HasPrefix(err.Error(), "producerclient: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
}
