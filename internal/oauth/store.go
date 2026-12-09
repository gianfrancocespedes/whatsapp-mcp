package oauth

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store persiste clientes, códigos y tokens. Códigos y tokens se guardan solo como hash.
type store struct{ pool *pgxpool.Pool }

type client struct {
	ID           string
	Name         string
	RedirectURIs []string
}

type authCode struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Resource      string
}

type tokenRow struct {
	Hash      string
	Kind      string // "access" | "refresh"
	ClientID  string
	Resource  string
	FamilyID  string
	ExpiresAt time.Time
}

type tokenRecord struct {
	tokenRow
	RevokedAt *time.Time
}

func (s *store) createClient(ctx context.Context, c client) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_clients (client_id, client_name, redirect_uris) VALUES ($1, $2, $3)`,
		c.ID, c.Name, c.RedirectURIs)
	return err
}

// getClient devuelve nil si el cliente no existe.
func (s *store) getClient(ctx context.Context, id string) (*client, error) {
	c := client{ID: id}
	err := s.pool.QueryRow(ctx,
		`SELECT client_name, redirect_uris FROM oauth_clients WHERE client_id = $1`, id,
	).Scan(&c.Name, &c.RedirectURIs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *store) createCode(ctx context.Context, hash string, c authCode, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_codes (code_hash, client_id, redirect_uri, code_challenge, resource, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		hash, c.ClientID, c.RedirectURI, c.CodeChallenge, c.Resource, expiresAt)
	return err
}

// consumeCode marca el código como usado de forma atómica y lo devuelve.
// Devuelve nil si no existe, ya se usó o venció.
func (s *store) consumeCode(ctx context.Context, hash string) (*authCode, error) {
	var c authCode
	err := s.pool.QueryRow(ctx,
		`UPDATE oauth_codes SET used_at = now()
		 WHERE code_hash = $1 AND used_at IS NULL AND expires_at > now()
		 RETURNING client_id, redirect_uri, code_challenge, resource`, hash,
	).Scan(&c.ClientID, &c.RedirectURI, &c.CodeChallenge, &c.Resource)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func insertTokens(ctx context.Context, tx pgx.Tx, rows []tokenRow) error {
	for _, r := range rows {
		if _, err := tx.Exec(ctx,
			`INSERT INTO oauth_tokens (token_hash, kind, client_id, resource, family_id, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6)`,
			r.Hash, r.Kind, r.ClientID, r.Resource, r.FamilyID, r.ExpiresAt); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) issueTokens(ctx context.Context, rows ...tokenRow) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return insertTokens(ctx, tx, rows) })
}

// rotateRefresh revoca el refresh token oldHash y emite los nuevos en una sola
// transacción. Devuelve false si el token ya no era válido (revocado o vencido).
func (s *store) rotateRefresh(ctx context.Context, oldHash string, rows ...tokenRow) (bool, error) {
	ok := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE oauth_tokens SET revoked_at = now()
			 WHERE token_hash = $1 AND kind = 'refresh' AND revoked_at IS NULL AND expires_at > now()`, oldHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		ok = true
		return insertTokens(ctx, tx, rows)
	})
	return ok, err
}

// getToken devuelve nil si el token no existe.
func (s *store) getToken(ctx context.Context, hash, kind string) (*tokenRecord, error) {
	r := tokenRecord{tokenRow: tokenRow{Hash: hash, Kind: kind}}
	err := s.pool.QueryRow(ctx,
		`SELECT client_id, resource, family_id, expires_at, revoked_at
		 FROM oauth_tokens WHERE token_hash = $1 AND kind = $2`, hash, kind,
	).Scan(&r.ClientID, &r.Resource, &r.FamilyID, &r.ExpiresAt, &r.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// revokeFamily revoca todos los tokens nacidos de una misma autorización.
func (s *store) revokeFamily(ctx context.Context, familyID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE oauth_tokens SET revoked_at = now() WHERE family_id = $1 AND revoked_at IS NULL`, familyID)
	return err
}
