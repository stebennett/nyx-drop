package auth

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestGrantStoreClaimsAndConsumption(t *testing.T) {
	now := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)
	store := NewGrantStore("first-secret")
	grant, expiry, err := store.Issue(now)
	if err != nil || !expiry.Equal(now.Add(GrantTTL)) {
		t.Fatalf("Issue = %v %v", expiry, err)
	}
	var claims grantClaims
	if !store.signer.verify(grantPurpose, grant, &claims) || claims.Use != "upload" || claims.Expiry != expiry.Unix() {
		t.Fatalf("claims = %+v", claims)
	}
	id, err := hex.DecodeString(claims.ID)
	if err != nil || len(id) != 16 {
		t.Fatalf("jti = %q: %v", claims.ID, err)
	}
	if NewGrantStore("other-secret").Consume(grant, now) || NewGrantStore("").Consume(grant, now) {
		t.Fatal("wrong or empty secret accepted a grant")
	}
	if store.Consume(grant+"x", now) || store.Consume(store.signer.SignSession("admin", expiry), now) {
		t.Fatal("tampered or other-purpose token accepted")
	}
	if !store.Consume(grant, now) || store.Consume(grant, now) {
		t.Fatal("grant was not single-use")
	}
	if !strings.Contains(grant, ".") {
		t.Fatal("grant missing signature")
	}
	other, _, err := store.Issue(now)
	if err != nil {
		t.Fatal(err)
	}
	if store.Consume(other, expiry) {
		t.Fatal("grant accepted at expiry boundary")
	}
	if len(store.spent) != 1 {
		t.Fatal("missing spent grant before sweep")
	}
	fresh, _, err := store.Issue(expiry)
	if err != nil || !store.Consume(fresh, expiry) || len(store.spent) != 1 {
		t.Fatalf("spent sweep = %d, err = %v", len(store.spent), err)
	}
}
