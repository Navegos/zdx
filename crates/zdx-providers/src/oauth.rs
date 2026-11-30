//! OAuth credentials of the subscription providers.
//!
//! The store is `<zdx home>/oauth.json` (0600). Rust only reads it: logins
//! (`zdx login`), refreshes, the Copilot token exchange, and the Muse Code
//! key re-mint run in the Go helper (`zdx-go auth`, `apps/shared/oauth`),
//! the one implementation, which writes the store under `oauth.lock`.
//! A model client loads its credentials here and, when the access token has
//! expired (or Meta rejected a key), asks the helper for new ones.
//! Tokens are never logged or displayed.

use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use anyhow::{Context, Result};
use serde::Deserialize;
use serde_json::{Value, json};
use zdx_tools::go_helper;

/// OAuth token cache filename.
const OAUTH_CACHE_FILE: &str = "oauth.json";

/// The request and reply version of `zdx-go auth helper` (its
/// `cli.Protocol`).
const HELPER_PROTOCOL: u64 = 1;

/// Returns the ZDX home directory (`$ZDX_HOME` or `~/.zdx`).
fn zdx_home() -> PathBuf {
    if let Ok(home) = std::env::var("ZDX_HOME") {
        return PathBuf::from(home);
    }

    // HOME on Unix, USERPROFILE on Windows
    let home = std::env::var_os("HOME")
        .or_else(|| std::env::var_os("USERPROFILE"))
        .map(PathBuf::from)
        .expect("Could not determine home directory");
    home.join(".zdx")
}

fn now_millis_u64() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .ok()
        .and_then(|d| u64::try_from(d.as_millis()).ok())
        .unwrap_or(u64::MAX)
}

/// OAuth credentials for a provider.
#[derive(Debug, Clone, Deserialize)]
pub struct OAuthCredentials {
    /// The refresh token (long-lived). Empty in credentials the helper
    /// returns: it never hands the refresh token back.
    #[serde(default)]
    pub refresh: String,
    /// The access token (short-lived)
    pub access: String,
    /// Expiry timestamp in milliseconds since epoch
    pub expires: u64,
    /// Optional account identifier for providers that require it
    #[serde(default)]
    pub account_id: Option<String>,
}

impl OAuthCredentials {
    /// Returns true if the access token is expired or about to expire.
    pub fn is_expired(&self) -> bool {
        now_millis_u64() >= self.expires
    }
}

/// Separator between a provider key and a named account in the cache key.
pub const ACCOUNT_SEPARATOR: char = '@';

/// Builds the OAuth cache key for a provider + optional named account.
///
/// The default (unnamed) account uses the bare provider key, so existing
/// single-account caches keep working untouched.
pub fn account_cache_key(provider_key: &str, account: Option<&str>) -> String {
    match account {
        Some(name) => format!("{provider_key}{ACCOUNT_SEPARATOR}{name}"),
        None => provider_key.to_string(),
    }
}

/// Splits a cache key into its provider key and optional account name.
pub fn split_cache_key(key: &str) -> (&str, Option<&str>) {
    match key.split_once(ACCOUNT_SEPARATOR) {
        Some((provider, account)) if !account.is_empty() => (provider, Some(account)),
        _ => (key, None),
    }
}

/// The stored credentials entry (`oauth.json` also carries `type`).
#[derive(Debug, Deserialize)]
struct StoredCredentials {
    #[serde(rename = "type")]
    _cred_type: String,
    refresh: String,
    access: String,
    expires: u64,
    account_id: Option<String>,
}

/// OAuth token cache structure.
/// Maps provider names to their credentials.
#[derive(Debug, Default, Clone)]
pub struct OAuthCache {
    /// Provider name -> credentials mapping.
    pub providers: HashMap<String, OAuthCredentials>,
}

impl OAuthCache {
    /// Returns the path to the OAuth cache file.
    pub fn cache_path() -> PathBuf {
        zdx_home().join(OAUTH_CACHE_FILE)
    }

    /// Loads the OAuth cache from disk.
    /// Returns an empty cache if the file doesn't exist.
    ///
    /// # Errors
    /// Returns an error if the operation fails.
    pub fn load() -> Result<Self> {
        let path = Self::cache_path();
        if !path.exists() {
            return Ok(Self::default());
        }

        let contents = fs::read_to_string(&path)
            .with_context(|| format!("Failed to read OAuth cache from {}", path.display()))?;
        let stored: HashMap<String, StoredCredentials> = serde_json::from_str(&contents)
            .with_context(|| format!("Failed to parse OAuth cache from {}", path.display()))?;
        let providers = stored
            .into_iter()
            .map(|(key, entry)| {
                let creds = OAuthCredentials {
                    refresh: entry.refresh,
                    access: entry.access,
                    expires: entry.expires,
                    account_id: entry.account_id,
                };
                (key, creds)
            })
            .collect();
        Ok(Self { providers })
    }

    /// Gets the credentials for a provider.
    pub fn get(&self, provider: &str) -> Option<&OAuthCredentials> {
        self.providers.get(provider)
    }

    /// Lists the accounts stored for a provider key, default account first.
    ///
    /// `None` represents the default (unnamed) account.
    pub fn accounts(&self, provider_key: &str) -> Vec<Option<String>> {
        let mut accounts: Vec<Option<String>> = self
            .providers
            .keys()
            .filter_map(|key| {
                let (provider, account) = split_cache_key(key);
                (provider == provider_key).then(|| account.map(ToString::to_string))
            })
            .collect();
        accounts.sort();
        accounts
    }
}

/// Loads the stored credentials of `provider_key`/`account`.
///
/// # Errors
/// Returns an error if the cache cannot be read.
pub fn load_credentials(
    provider_key: &str,
    account: Option<&str>,
) -> Result<Option<OAuthCredentials>> {
    let cache = OAuthCache::load()?;
    Ok(cache
        .get(&account_cache_key(provider_key, account))
        .cloned())
}

/// The `zdx login` command that stores credentials for an account.
#[must_use]
pub fn login_hint(flag: &str, account: Option<&str>) -> String {
    account.map_or_else(
        || format!("zdx login --{flag}"),
        |name| format!("zdx login --{flag} --account {name}"),
    )
}

/// Loads the credentials of `provider_key`/`account`, renewed by the Go
/// helper when the access token has expired. `login_flag` names the
/// `zdx login` flag the not-logged-in error suggests.
///
/// # Errors
/// Returns an error if no credentials are stored, the cache cannot be read,
/// or the renewal fails.
pub async fn fresh_credentials(
    provider_key: &str,
    account: Option<&str>,
    label: &str,
    login_flag: &str,
) -> Result<OAuthCredentials> {
    let creds = load_credentials(provider_key, account)?.ok_or_else(|| {
        anyhow::anyhow!(
            "No {label} OAuth credentials found. Run '{}' to authenticate.",
            login_hint(login_flag, account)
        )
    })?;
    if !creds.is_expired() {
        return Ok(creds);
    }
    let request = json!({"op": "refresh", "provider": provider_key, "account": account});
    helper(request)
        .await
        .with_context(|| format!("Failed to refresh the {label} OAuth token"))
}

/// Replaces a Muse Code key Meta rejected and returns the new credentials.
///
/// The helper compares and swaps under the cache lock: a stored key other
/// than `rejected_key` means another process already re-minted, and that
/// key is reused instead of calling the rate-limited mint endpoint again.
///
/// # Errors
/// Returns an error if no credentials are stored or the re-mint fails.
pub async fn remint_rejected_key(
    provider_key: &str,
    account: Option<&str>,
    rejected_key: &str,
) -> Result<OAuthCredentials> {
    let request = json!({
        "op": "remint",
        "provider": provider_key,
        "account": account,
        "rejected": rejected_key,
    });
    helper(request).await
}

/// Runs one `zdx-go auth helper` request on this home and returns its
/// credentials. The request (which may carry a rejected key) goes on stdin.
async fn helper(mut request: Value) -> Result<OAuthCredentials> {
    request["zdx_version"] = json!(env!("CARGO_PKG_VERSION"));
    let home = zdx_home();
    tokio::task::spawn_blocking(move || {
        let program = go_helper::program("zdx renews OAuth tokens with it")
            .map_err(|err| anyhow::anyhow!(err.message()))?;
        call_helper(&program, &home, request)
    })
    .await
    .context("The OAuth helper task failed")?
}

fn call_helper(program: &Path, home: &Path, request: Value) -> Result<OAuthCredentials> {
    let reply = go_helper::call(
        program,
        &["auth", "helper"],
        &[("ZDX_HOME", home.as_os_str())],
        HELPER_PROTOCOL,
        request,
    )
    .map_err(|err| anyhow::anyhow!(err.message()))?;
    serde_json::from_value(reply["credentials"].clone())
        .context("The OAuth helper reply has no valid credentials")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn account_cache_keys_round_trip() {
        assert_eq!(account_cache_key("claude-cli", None), "claude-cli");
        assert_eq!(
            account_cache_key("claude-cli", Some("work")),
            "claude-cli@work"
        );
        assert_eq!(split_cache_key("claude-cli"), ("claude-cli", None));
        assert_eq!(
            split_cache_key("claude-cli@work"),
            ("claude-cli", Some("work"))
        );
    }

    #[test]
    fn cache_lists_default_account_first() {
        let mut cache = OAuthCache::default();
        for key in ["claude-cli@work", "claude-cli", "openai-codex"] {
            cache.providers.insert(
                key.to_string(),
                OAuthCredentials {
                    refresh: "r".to_string(),
                    access: "a".to_string(),
                    expires: 0,
                    account_id: None,
                },
            );
        }

        assert_eq!(
            cache.accounts("claude-cli"),
            vec![None, Some("work".to_string())]
        );
    }

    #[test]
    fn credentials_expire_at_their_stored_time() {
        let now = now_millis_u64();
        let creds = |expires| OAuthCredentials {
            refresh: String::new(),
            access: String::new(),
            expires,
            account_id: None,
        };
        assert!(creds(now - 1000).is_expired());
        assert!(!creds(now + 60_000).is_expired());
        assert!(!creds(u64::MAX).is_expired());
    }

    #[cfg(unix)]
    #[test]
    fn the_helper_gets_the_request_on_stdin_and_this_home() {
        use std::os::unix::fs::PermissionsExt as _;

        let dir = tempfile::tempdir().unwrap();
        let seen = dir.path().join("seen");
        let program = dir.path().join("fake-zdx-go");
        std::fs::write(
            &program,
            format!(
                "#!/bin/sh\n{{ cat; echo; echo \"$ZDX_HOME $*\"; }} > '{}'\necho '{{\"protocol\":1,\"credentials\":{{\"access\":\"new\",\"expires\":7,\"account_id\":null}}}}'\n",
                seen.display()
            ),
        )
        .unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();

        let request = json!({"op": "remint", "provider": "muse-code", "account": "work", "rejected": "old-key"});
        let creds = call_helper(&program, Path::new("/synthetic/home"), request).unwrap();
        assert_eq!((creds.access.as_str(), creds.expires), ("new", 7));
        assert!(creds.refresh.is_empty() && creds.account_id.is_none());

        let seen = std::fs::read_to_string(seen).unwrap();
        let (line, rest) = seen.split_once('\n').unwrap();
        let sent: Value = serde_json::from_str(line).unwrap();
        assert_eq!(sent["rejected"], "old-key");
        assert_eq!(sent["protocol"], 1);
        assert_eq!(rest.trim(), "/synthetic/home auth helper");
    }

    #[cfg(unix)]
    #[test]
    fn a_helper_refusal_is_its_message() {
        use std::os::unix::fs::PermissionsExt as _;

        let dir = tempfile::tempdir().unwrap();
        let program = dir.path().join("fake-zdx-go");
        std::fs::write(
            &program,
            "#!/bin/sh\ncat >/dev/null\necho '{\"protocol\":1,\"error\":{\"code\":\"failed\",\"message\":\"Claude CLI token refresh failed (HTTP 400 Bad Request): invalid_grant\"}}'\n",
        )
        .unwrap();
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755)).unwrap();
        let err = call_helper(&program, Path::new("/h"), json!({"op": "refresh"})).unwrap_err();
        assert!(err.to_string().contains("invalid_grant"), "{err}");
    }

    /// The real helper on a temp home: credentials another process already
    /// renewed (not expired) and a key another process already re-minted
    /// come back as stored, with no provider call.
    #[test]
    fn the_real_helper_reuses_what_another_process_renewed() {
        if !go_helper::available_for_tests() {
            return;
        }
        let program = go_helper::program("tests").unwrap();
        let home = tempfile::tempdir().unwrap();
        std::fs::write(
            home.path().join(OAUTH_CACHE_FILE),
            r#"{"claude-cli@work":{"type":"oauth","refresh":"r","access":"fresh","expires":18446744073709551615,"account_id":"id"},
               "muse-code":{"type":"oauth","refresh":"identity","access":"LLM|current","expires":18446744073709551615}}"#,
        )
        .unwrap();
        let refresh = json!({"op": "refresh", "provider": "claude-cli", "account": "work", "zdx_version": "0.0.0-test"});
        let creds = call_helper(&program, home.path(), refresh).unwrap();
        assert_eq!(creds.access, "fresh");
        assert_eq!(creds.account_id.as_deref(), Some("id"));
        assert!(
            creds.refresh.is_empty(),
            "the helper never returns the refresh token"
        );

        let remint = json!({"op": "remint", "provider": "muse-code", "account": null, "rejected": "LLM|older", "zdx_version": "0.0.0-test"});
        let creds = call_helper(&program, home.path(), remint).unwrap();
        assert_eq!(creds.access, "LLM|current");

        let missing = json!({"op": "refresh", "provider": "grok-build", "account": null});
        let err = call_helper(&program, home.path(), missing).unwrap_err();
        assert!(err.to_string().contains("not logged in"), "{err}");
    }
}
