package domain

import "time"

// GitHubAppLegacyRowID is the row id of the App stored before a Station could
// hold more than one (ADR 0074). Its sealed envelope binds this id, so it is
// kept. Apps created since then get generated ids.
const GitHubAppLegacyRowID = "station"

// MaxGitHubApps is how many GitHub Apps one Station stores. A Station holds
// at most one App per GitHub account (ADR 0074).
const MaxGitHubApps = 10

// GitHubApp is one of the Station's GitHub Apps (ADR 0061, ADR 0074). ID is
// Meridian's row id; AppID is GitHub's numeric App id. OwnerLogin is the
// account that owns the App, unique on the Station without regard to case.
// The private key, webhook secret, and client secret live only in the sealed
// envelope.
type GitHubApp struct {
	ID              string
	AppID           int64
	Slug            string
	Name            string
	ClientID        string
	HTMLURL         string
	OwnerLogin      string
	OwnerType       string
	WebhookActive   bool
	CreatedBy       UserID
	EnvelopeVersion uint16
	KEKID           string
	KEKVersion      uint32
	Nonce           []byte
	Ciphertext      []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

// GitHubAppInstallation is one install of a Station App, on a user account or
// an organization. AppRowID is the GitHubApp.ID it belongs to.
// RepositorySelection is "all" or "selected".
type GitHubAppInstallation struct {
	ID                  int64
	AppRowID            string
	AccountLogin        string
	AccountType         string
	RepositorySelection string
	Suspended           bool
	UpdatedAt           time.Time
}

// ValidGitHubAppRowID reports whether id can name a stored App.
func ValidGitHubAppRowID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
