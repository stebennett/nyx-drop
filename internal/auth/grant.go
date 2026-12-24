package auth

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

const GrantTTL = 15 * time.Minute
const grantPurpose = "nyx-drop/upload-grant/v1"

type grantClaims struct {
	Use    string `json:"use"`
	Expiry int64  `json:"exp"`
	ID     string `json:"jti"`
}

// GrantStore serializes consumption and forgets spent IDs after expiration.
// It is process-local by design: a restart may reopen the remaining grant window.
type GrantStore struct {
	signer *Signer
	mu     sync.Mutex
	spent  map[string]int64
}

func NewGrantStore(secret string) *GrantStore {
	return &GrantStore{signer: NewSigner(secret), spent: make(map[string]int64)}
}

func (s *GrantStore) Issue(now time.Time) (string, time.Time, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", time.Time{}, err
	}
	expiry := now.UTC().Add(GrantTTL).Truncate(time.Second)
	payload, _ := json.Marshal(grantClaims{Use: "upload", Expiry: expiry.Unix(), ID: hex.EncodeToString(id)})
	return s.signer.sign(grantPurpose, payload), expiry, nil
}

// Consume validates the purpose, signature, expiry and ID, then atomically
// records the ID before any request body is read. One failed upload still
// consumes its grant; callers must obtain a new one to retry.
func (s *GrantStore) Consume(token string, now time.Time) bool {
	var claims grantClaims
	if !s.signer.verify(grantPurpose, token, &claims) || claims.Use != "upload" || claims.ID == "" || now.Unix() >= claims.Expiry {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, exp := range s.spent {
		if now.Unix() >= exp {
			delete(s.spent, id)
		}
	}
	if _, used := s.spent[claims.ID]; used {
		return false
	}
	s.spent[claims.ID] = claims.Expiry
	return true
}
