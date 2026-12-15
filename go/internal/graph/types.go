package graph

// Account and token-holder context every Graph call takes (moved from internal/app
// accounts_types.go and tokenstore.go).

// IgLoginRoute selects the Graph host (facebook or instagram login).
type IgLoginRoute string

const (
	LoginFacebook  IgLoginRoute = "facebook"
	LoginInstagram IgLoginRoute = "instagram"
)

// TokenAccountCtx: which token holder a call operates on (a manifest account).
type TokenAccountCtx struct {
	Key      string       // holder key: the manifest account slug
	TokenKey string       // vault key (folder reel-drop) with the long-lived token
	Login    IgLoginRoute // selects the Graph host and salts the fingerprint
	IgUserID string       // optional pinned app-scoped IG user id
}

// IgAccountContext: TokenAccountCtx plus the manifest
// account's slug/label/default flag. Defined here because every Graph caller
// (instagram.go) depends on it; accounts.go owns construction.

type IgAccountContext struct {
	TokenAccountCtx
	Slug      string
	Label     string
	IsDefault bool
}
