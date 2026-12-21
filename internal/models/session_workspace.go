package models

import "time"

// SessionFileEntry is one bounded entry in a session workspace listing. Dir
// distinguishes directories from files; Size is zero for directories when the
// underlying filesystem does not report a useful size.
type SessionFileEntry struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

// SessionFile is a UTF-8 text file in an owner's session workspace. Content is
// populated for reads and writes; listings use SessionFileEntry instead so a
// directory walk never returns file contents implicitly.
type SessionFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Size    int64  `json:"size"`
}

// SessionDraft is the server-side, owner-reviewed capture of a session's
// workspace diff. SeedID records the project output created/attached by push;
// it does not make the session visible to project members.
type SessionDraft struct {
	Diff      string    `json:"diff"`
	SeedID    *string   `json:"seed_id,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}
