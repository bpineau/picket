package roots

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func TestBundle(t *testing.T) {
	if fmt.Sprintf("%x", sha256.Sum256(bundle)) != "427c064216761a1e72a8b30f0d954d08cb6e4435a82091fb865afd20c8497285" {
		t.Fatal("unexpected bundle checksum")
	}
	if Pool() == nil {
		t.Fatal("no pool")
	}
}

func TestInvalidBundlePanics(t *testing.T) {
	embedded := bundle
	bundle = []byte("not a certificate")
	defer func() {
		bundle = embedded
		if recover() == nil {
			t.Fatal("an unusable trust store must stop picket at start")
		}
	}()
	Pool()
}
