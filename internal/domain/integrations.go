package domain

// PushTarget is one destination for notifications of new inbox mail. The address and the token are
// sealed; URLHint is the part of the address the settings page shows.
type PushTarget struct {
	ID              string
	Name            string
	Format          string // bark | ntfy | gotify | json
	URLCiphertext   []byte
	URLHint         string
	TokenCiphertext []byte
	// AccountIDs limits the target to these accounts; empty means every account.
	AccountIDs     []int64
	IncludeSender  bool
	IncludeSubject bool
	IncludeCode    bool
	IncludeLink    bool
	Enabled        bool
	// Failures counts consecutive failed deliveries; LastError is the latest one's reason, empty after a success.
	Failures        int
	LastError       string
	LastDeliveredAt int64
	Revision        int64
	CreatedAt       int64
	UpdatedAt       int64
}

// SignInCode is the authenticator that signing in to the web page asks for, as stored.
type SignInCode struct {
	SecretCiphertext []byte
	LastCounter      int64
	RecoveryCodes    int
	CreatedAt        int64
}

// APIToken is a personal API token as stored: its hash, never the token.
type APIToken struct {
	ID        string
	Name      string
	TokenHash []byte
	Scopes    string // space separated
	// AccountIDs and TempMailboxIDs are the mailboxes the token is for, space separated; empty for all.
	AccountIDs     string
	TempMailboxIDs string
	CreatedAt      int64
	ExpiresAt      int64
	LastUsedAt     int64
}
