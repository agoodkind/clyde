package oauthcredentials

// Scopes returns the Google OAuth permissions for Antigravity access.
//
// Browser sign-in requests all five permissions when creating a token.
//
// Results:
//   - cloud-platform: authorizes Code Assist generation and project lookup.
//   - userinfo.email and userinfo.profile: identify the signed-in account.
//   - cclog and experimentsandconfigs: match the Antigravity scope set.
func Scopes() []string {
	return []string{
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
		"https://www.googleapis.com/auth/cclog",
		"https://www.googleapis.com/auth/experimentsandconfigs",
	}
}
