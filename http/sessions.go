package fbhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

type sessionRecord struct {
	ID      string    `json:"id"`
	Owner   uint      `json:"owner"`
	Created time.Time `json:"created"`
	Seen    time.Time `json:"lastSeen"`
	Expires time.Time `json:"expires"`
	Agent   string    `json:"agent"`
	Revoked bool      `json:"revoked"`
}
type storedSession struct {
	sessionRecord
	Credential string
}

func credentialHash(p string) string { b := sha256.Sum256([]byte(p)); return hex.EncodeToString(b[:]) }
func sessionKey(tk *authToken, r *http.Request) string {
	if tk.ID != "" {
		return tk.ID
	}
	raw, _ := (extractor{}).ExtractToken(r)
	return "legacy-" + credentialHash(raw)
}
func sessionValid(r *http.Request, d *data, tk *authToken) bool {
	if d.features == nil {
		return true
	}
	if tk.ExpiresAt == nil {
		return false
	}
	id := sessionKey(tk, r)
	password := credentialHash(d.user.Password)
	valid, needsWrite := false, false
	check := func(tx *bolt.Tx) error {
		// Recheck inside the write transaction in case another request revoked
		// the session while we were acquiring the writer lock.
		valid = false
		now := time.Now()
		b := tx.Bucket([]byte("sessions-v1"))
		v := b.Get([]byte(id))
		var s storedSession
		if v == nil {
			if tk.ID != "" {
				return nil
			}
			s.sessionRecord = sessionRecord{ID: id, Owner: d.user.ID, Created: now, Seen: now, Expires: tk.ExpiresAt.Time, Agent: boundedAgent(r.UserAgent())}
			s.Credential = password
		} else if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		if s.Revoked || s.Owner != d.user.ID || !now.Before(s.Expires) || s.Credential != password {
			return nil
		}
		valid = true
		if v != nil && now.Sub(s.Seen) < time.Minute {
			return nil
		}
		if !tx.Writable() {
			needsWrite = true
			return nil
		}
		s.Seen = now
		return putJSON(tx, "sessions-v1", id, s)
	}
	journal := d.features.m.journal
	if journal.View(check) != nil || (needsWrite && journal.Update(check) != nil) || !valid {
		return false
	}
	d.sessionID = id
	return true
}

func boundedAgent(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
func mintSession(r *http.Request, d *data, owner uint, password string) (string, error) {
	if d.features == nil {
		return "", nil
	}
	if d.sessionID != "" {
		return d.sessionID, nil
	}
	id, e := randomUploadID()
	if e != nil {
		return "", e
	}
	s := storedSession{sessionRecord: sessionRecord{ID: id, Owner: owner, Created: time.Now(), Seen: time.Now(), Expires: time.Now().Add(30 * 24 * time.Hour), Agent: boundedAgent(r.UserAgent())}, Credential: credentialHash(password)}
	e = d.features.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("sessions-v1"))
		var live []storedSession
		var stale []string
		c := b.Cursor()
		count := 0
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var old storedSession
			if e := json.Unmarshal(v, &old); e != nil {
				return e
			}
			if time.Now().After(old.Expires) || (old.Revoked && !strings.HasPrefix(old.ID, "legacy-")) {
				stale = append(stale, string(k))
				continue
			}
			count++
			if old.Owner == owner && !old.Revoked {
				live = append(live, old)
			}
		}
		// Finish traversing first. A delete can change cursor positions.
		for _, k := range stale {
			if err := b.Delete([]byte(k)); err != nil {
				return err
			}
		}
		if count >= 10000 {
			return errors.New("session capacity reached; revoke unused sessions")
		}
		sort.Slice(live, func(i, j int) bool { return live[i].Seen.Before(live[j].Seen) })
		for len(live) >= 50 {
			old := live[0]
			live = live[1:]
			old.Revoked = true
			if err := putJSON(tx, "sessions-v1", old.ID, old); err != nil {
				return err
			}
		}

		return putJSON(tx, "sessions-v1", id, s)
	})
	return id, e
}

var sessionsHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if d.features == nil {
		return http.StatusServiceUnavailable, nil
	}
	out := []map[string]any{}
	target := r.URL.Query().Get("id")
	if target == "current" {
		target = d.sessionID
	}
	run := d.features.m.journal.View
	if r.Method == http.MethodDelete {
		run = d.features.m.journal.Update
	}
	e := run(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("sessions-v1"))
		var revoked []storedSession
		err := b.ForEach(func(k, v []byte) error {
			var s storedSession
			if e := json.Unmarshal(v, &s); e != nil {
				return e
			}
			if s.Owner != d.user.ID && !d.user.Perm.Admin {
				return nil
			}
			if r.Method == http.MethodDelete && (target == string(k) || target == "all" && s.Owner == d.user.ID) {
				s.Revoked = true
				revoked = append(revoked, s)
				return nil
			}
			if !s.Revoked && time.Now().Before(s.Expires) {
				out = append(out, map[string]any{"id": s.ID, "owner": s.Owner, "created": s.Created, "lastSeen": s.Seen, "expires": s.Expires, "agent": s.Agent, "current": s.ID == d.sessionID})
			}
			return nil
		})
		if err != nil {
			return err
		}
		// bbolt prohibits mutating a bucket during ForEach.
		for _, s := range revoked {
			if err := putJSON(tx, "sessions-v1", s.ID, s); err != nil {
				return err
			}
		}
		return nil
	})
	if e != nil {
		return http.StatusInternalServerError, e
	}
	return renderJSON(w, r, out)
})

// Session expiration bounds renewal even if a client remains open indefinitely.
func sessionExpiry(d *data, fallback time.Time) time.Time {
	if d.features == nil || d.sessionID == "" {
		return fallback
	}
	_ = d.features.m.journal.View(func(tx *bolt.Tx) error {
		var s storedSession
		if json.Unmarshal(tx.Bucket([]byte("sessions-v1")).Get([]byte(d.sessionID)), &s) == nil && s.Expires.Before(fallback) {
			fallback = s.Expires
		}
		return nil
	})
	return fallback
}
