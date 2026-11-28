package tempmail

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type ShareService struct {
	shareRepo   ports.PublicShareRepo
	mailboxRepo ports.TempMailboxRepo
	messageRepo ports.TempMessageRepo
	publicURL   string
}

func NewShareService(
	shareRepo ports.PublicShareRepo,
	mailboxRepo ports.TempMailboxRepo,
	messageRepo ports.TempMessageRepo,
	publicURL string,
) *ShareService {
	return &ShareService{
		shareRepo:   shareRepo,
		mailboxRepo: mailboxRepo,
		messageRepo: messageRepo,
		publicURL:   publicURL,
	}
}

type CreateShareInput struct {
	Kind     string `json:"kind"` // temp_message | temp_mailbox
	TargetID int64  `json:"target_id"`
	TTLHours *int   `json:"ttl_hours"`
}

type ShareResult struct {
	Share    domain.PublicShare `json:"share"`
	ShareURL string             `json:"share_url"`
}

func (s *ShareService) CreateShare(ctx context.Context, input CreateShareInput) (ShareResult, error) {
	now := time.Now().UnixMilli()

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return ShareResult{}, err
	}
	plainToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(plainToken))

	var expiresAt *int64
	if input.TTLHours != nil && *input.TTLHours > 0 {
		exp := now + (time.Duration(*input.TTLHours) * time.Hour).Milliseconds()
		expiresAt = &exp
	}

	prefix := plainToken[:6]
	share := domain.PublicShare{
		Kind:        input.Kind,
		TokenHash:   tokenHash[:],
		TokenPrefix: prefix,
		ExpiresAt:   expiresAt,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	if input.Kind == "temp_message" {
		// Verify message exists
		if _, err := s.messageRepo.GetTempMessage(ctx, input.TargetID); err != nil {
			return ShareResult{}, err
		}
		share.TempMessageID = &input.TargetID
	} else if input.Kind == "temp_mailbox" {
		// Verify mailbox exists
		if _, err := s.mailboxRepo.GetTempMailbox(ctx, input.TargetID); err != nil {
			return ShareResult{}, err
		}
		share.TempMailboxID = &input.TargetID
	} else {
		return ShareResult{}, ports.Invalidf("invalid share kind: %s", input.Kind)
	}

	if err := s.shareRepo.CreatePublicShare(ctx, &share); err != nil {
		return ShareResult{}, err
	}

	shareURL := s.publicURL + "/s/" + plainToken
	return ShareResult{
		Share:    share,
		ShareURL: shareURL,
	}, nil
}

func (s *ShareService) RotateShare(ctx context.Context, id int64) (ShareResult, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return ShareResult{}, err
	}
	plainToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(plainToken))
	prefix := plainToken[:6]

	if err := s.shareRepo.RotatePublicShareToken(ctx, id, tokenHash[:], prefix); err != nil {
		return ShareResult{}, err
	}
	// The share comes back with the URL, as OpenAPI promises: its token_prefix is
	// the only way a client can tell the new link from the one it replaced.
	share, err := s.Share(ctx, id)
	if err != nil {
		return ShareResult{}, err
	}

	shareURL := s.publicURL + "/s/" + plainToken
	return ShareResult{
		Share:    share,
		ShareURL: shareURL,
	}, nil
}

// Share returns one share by id, expired or not: the owner manages every link they
// made.
func (s *ShareService) Share(ctx context.Context, id int64) (domain.PublicShare, error) {
	return FindShare(ctx, s.shareRepo, id)
}

// FindShare looks one share up by id. The repository has no single-row read by id,
// and the list is one row per link the owner made, so it is searched.
func FindShare(ctx context.Context, repo ports.PublicShareRepo, id int64) (domain.PublicShare, error) {
	shares, err := repo.ListPublicShares(ctx)
	if err != nil {
		return domain.PublicShare{}, err
	}
	for _, share := range shares {
		if share.ID == id {
			return share, nil
		}
	}
	return domain.PublicShare{}, ports.NotFoundf("share_not_found")
}

func (s *ShareService) GetByToken(ctx context.Context, plainToken string) (domain.PublicShare, error) {
	tokenHash := sha256.Sum256([]byte(plainToken))
	now := time.Now().UnixMilli()
	return s.shareRepo.GetPublicShareByTokenHash(ctx, tokenHash[:], now)
}
