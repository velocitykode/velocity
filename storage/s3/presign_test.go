package s3

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// errNoCreds is the error the presign credentials give.
var errNoCreds = errors.New("credentials gone")

// headOnly gives the fake's key for every call but a GetObject, so the HEAD
// a link starts with passes and its presign fails.
type headOnly struct{}

// Retrieve returns the fake's key, or errNoCreds for a GetObject.
func (headOnly) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if awsmiddleware.GetOperationName(ctx) == "GetObject" {
		return aws.Credentials{}, errNoCreds
	}

	return aws.Credentials{AccessKeyID: fakeID, SecretAccessKey: fakeSecret}, nil
}

func TestLinkPresignFails(t *testing.T) {
	// Start a store whose credentials fail when the link is signed.
	fake, srv := newFake(t)
	fakeEnv(t, srv)
	s, err := newStore(t.Context(), fakeConfig(), func(o *s3.Options) { o.Credentials = headOnly{} })
	if err != nil {
		t.Fatal(err)
	}

	// Store a file, so the HEAD finds it.
	fake.objects["img/a"] = newObject(pngBytes, "image/png")

	// The link fails with the signing error, naming the call and key.
	u, err := s.URL(t.Context(), "img/a", time.Minute)
	if !errors.Is(err, errNoCreds) || u != "" || !strings.Contains(err.Error(), "img/a") {
		t.Fatalf("URL = %q, %v; want errNoCreds naming the key", u, err)
	}
}
