use std::time::Duration;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub struct RemoteId(pub i32);

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum ProviderKind {
    Dropbox,
    /// Filen through rclone's backend in Syncative's fork, which also reads and writes the SHA-512 Filen's own apps keep (doc/providers/new-providers.md).
    Filen,
    GDrive,
    /// Jottacloud through rclone's backend, with the event stream followed by Syncative's fork (doc/providers/new-providers.md).
    Jottacloud,
    /// Koofr through rclone's backend, with the event stream followed by Syncative's fork (doc/providers/new-providers.md).
    Koofr,
    /// A folder on this device (rclone's `alias` onto it), e.g. a USB disk or a network share mounted by the system.
    Local,
    /// MEGA through rclone's backend in Syncative's fork, which keeps modification times, fingerprints and versions (doc/providers/mega.md).
    Mega,
    Nextcloud,
    OneDrive,
    /// ownCloud Classic or Infinite Scale: rclone's WebDAV backend with vendor `owncloud` or `infinitescale`, which Syncative tells from the server's status.php.
    OwnCloud,
    ProtonDrive,
}

impl ProviderKind {
    pub const ALL: [Self; 11] = [
        Self::Dropbox,
        Self::Filen,
        Self::GDrive,
        Self::Jottacloud,
        Self::Koofr,
        Self::Local,
        Self::Mega,
        Self::Nextcloud,
        Self::OneDrive,
        Self::OwnCloud,
        Self::ProtonDrive,
    ];

    /// The rclone backend type of a remote of this kind.
    pub const fn rclone_type(self) -> &'static str {
        match self {
            Self::Dropbox => "dropbox",
            Self::Filen => "filen",
            Self::GDrive => "drive",
            Self::Jottacloud => "jottacloud",
            Self::Koofr => "koofr",
            Self::Local => "alias",
            Self::Mega => "mega",
            // Syncative's own Proton backend (src/go/proton/rclonefs).
            Self::ProtonDrive => "native-proton",
            // Nextcloud and ownCloud are the WebDAV remotes Syncative sets up; the vendor tells them apart.
            Self::Nextcloud | Self::OwnCloud => "webdav",
            Self::OneDrive => "onedrive",
        }
    }

    /// The kind of a remote of rclone backend type `t`; a WebDAV remote counts as Nextcloud, see [`Self::from_rclone_config`] for ownCloud. Unrecognised types return `None`, treated as "no provider-specific quirks".
    pub fn from_rclone_type(t: &str) -> Option<Self> {
        Self::ALL
            .into_iter()
            .filter(|kind| *kind != Self::OwnCloud)
            .find(|kind| kind.rclone_type() == t)
    }

    /// The kind of a remote of rclone backend type `t` with the WebDAV vendor `vendor`.
    pub fn from_rclone_config(t: &str, vendor: Option<&str>) -> Option<Self> {
        match (t, vendor) {
            ("webdav", Some(OWNCLOUD_VENDOR | INFINITE_SCALE_VENDOR)) => Some(Self::OwnCloud),
            _ => Self::from_rclone_type(t),
        }
    }

    /// Interval a fresh remote of this kind should be created with.
    pub fn default_interval(self) -> Interval {
        Interval::FifteenSeconds
    }

    /// Whether the pass watches stderr for the rate-limit warnings rclone's own backends log ([`crate::infrastructure::errors::RATE_LIMIT_MARKERS`]); Syncative's Proton backend logs none of them.
    pub fn uses_rclone_transport(self) -> bool {
        !matches!(self, Self::ProtonDrive)
    }

    /// Whether the provider treats names that differ only in upper and lower case as the same name (rclone's `CaseInsensitive` feature of these backends; checked against each provider). A Local folder depends on its file system, which the sync checks on the disk.
    pub fn ignores_case(self) -> bool {
        matches!(
            self,
            Self::Dropbox | Self::Filen | Self::Jottacloud | Self::Koofr | Self::OneDrive
        )
    }

    /// Offered only with the beta features on; such remotes carry the beta mark after their name. The one list of beta providers: taking one out here drops its mark from the picker and from every remote of it, as names are stored without the mark.
    pub fn is_beta(self) -> bool {
        matches!(
            self,
            Self::Jottacloud
                | Self::Nextcloud
                | Self::OneDrive
                | Self::Local
                | Self::Mega
                | Self::OwnCloud
                | Self::Filen
                | Self::Koofr
        )
    }
}

/// The folder at the top of a Proton Drive below which the backend offers the folders other accounts share with this one, as `Shared with me/<name> (<owner's address>)` (`src/go/proton/rclonefs/shared.go`, which has the same name). It is only a path: no listing of the drive holds it.
pub const SHARED_WITH_ME: &str = "Shared with me";

/// The name of the shared folder a path below [`SHARED_WITH_ME`] leads into, and the rest of the path. `None` for a path in the user's own drive, also in a real folder of that name: only the names of shared folders give their owner's address.
fn shared_folder(remote_path: &str) -> Option<(&str, Option<&str>)> {
    let below = remote_path
        .strip_prefix(SHARED_WITH_ME)?
        .strip_prefix('/')?;
    let (name, rest) = match below.split_once('/') {
        Some((name, rest)) => (name, Some(rest)),
        None => (below, None),
    };
    // Two of the same name and owner end in ` [<start of the share's ID>]`.
    let named = match name.strip_suffix(']') {
        Some(cut) => cut.rsplit_once(" [")?.0,
        None => name,
    };
    let owner = named.strip_suffix(')')?.rsplit_once(" (")?.1;
    owner.contains('@').then_some((name, rest))
}

/// Whether `remote_path` is a folder somebody else shares with the user, or lies in one.
pub fn is_shared_with_me(remote_path: &str) -> bool {
    shared_folder(remote_path).is_some()
}

/// Whether `remote_path` is the shared folder itself.
pub fn is_shared_root(remote_path: &str) -> bool {
    shared_folder(remote_path).is_some_and(|(_, rest)| rest.is_none())
}

/// rclone's WebDAV vendors of the ownCloud products: Classic (ownCloud 10) and Infinite Scale.
pub const OWNCLOUD_VENDOR: &str = "owncloud";
pub const INFINITE_SCALE_VENDOR: &str = "infinitescale";

#[derive(Clone, Debug)]
pub struct Remote {
    pub id: RemoteId,
    pub name: String,
    pub policy: SyncPolicy,
    /// Filled in after loading by [`crate::domain::ports::BackendClient::fill_provider_kinds`], in the app and in the engine. Picks the sign-in dialog, the settings card's account row and whether a pass watches stderr for rate limits.
    pub provider_kind: Option<ProviderKind>,
}

impl Remote {
    /// The name as the window shows it: with the beta mark (🧪) for a provider that's a beta feature.
    pub fn title(&self) -> String {
        crate::services::preferences::beta::marked(
            &self.name,
            self.provider_kind.is_some_and(ProviderKind::is_beta),
        )
    }
}

/// The space a provider reports for a remote. `total` is the quota —
/// `None` when the backend knows only what's used (or reports the
/// quota as unlimited).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct RemoteUsage {
    pub used: u64,
    pub total: Option<u64>,
}

/// Per-remote sync cadence. Fixed to a handful of discrete choices —
/// any other value coming out of the DB is rounded to the nearest one.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SyncPolicy {
    pub interval: Interval,
    pub enabled: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Interval {
    FiveSeconds,
    FifteenSeconds,
    ThirtySeconds,
    OneMinute,
    FiveMinutes,
    FifteenMinutes,
    ThirtyMinutes,
    OneHour,
}

impl Interval {
    pub const ALL: [Interval; 8] = [
        Interval::FiveSeconds,
        Interval::FifteenSeconds,
        Interval::ThirtySeconds,
        Interval::OneMinute,
        Interval::FiveMinutes,
        Interval::FifteenMinutes,
        Interval::ThirtyMinutes,
        Interval::OneHour,
    ];

    pub fn duration(self) -> Duration {
        Duration::from_secs(self.seconds())
    }

    pub fn seconds(self) -> u64 {
        match self {
            Interval::FiveSeconds => 5,
            Interval::FifteenSeconds => 15,
            Interval::ThirtySeconds => 30,
            Interval::OneMinute => 60,
            Interval::FiveMinutes => 300,
            Interval::FifteenMinutes => 900,
            Interval::ThirtyMinutes => 1_800,
            Interval::OneHour => 3_600,
        }
    }

    /// Map an arbitrary seconds value to the closest supported choice.
    pub fn from_seconds(secs: u64) -> Self {
        Self::ALL
            .into_iter()
            .min_by_key(|i| i.seconds().abs_diff(secs))
            .unwrap_or(Interval::FifteenSeconds)
    }
}

impl Default for SyncPolicy {
    fn default() -> Self {
        Self {
            interval: Interval::FifteenSeconds,
            enabled: true,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn remote_with(kind: Option<ProviderKind>, picked: Interval) -> Remote {
        Remote {
            id: RemoteId(1),
            name: "Remote".to_owned(),
            policy: SyncPolicy {
                interval: picked,
                enabled: true,
            },
            provider_kind: kind,
        }
    }

    /// The mark comes from the provider kind at display time, never from the stored name, so it disappears with the kind's beta status.
    #[test]
    fn paths_of_shared_folders_are_known_by_their_owner() {
        let project = "Shared with me/Project (alice@example.com)";
        for root in [project, &format!("{project} [MDAxMi1z]")] {
            assert!(is_shared_with_me(root) && is_shared_root(root), "{root}");
            let inside = format!("{root}/Notes (old)/a");
            assert!(
                is_shared_with_me(&inside) && !is_shared_root(&inside),
                "{inside}"
            );
        }
        for own in [
            "",
            "Shared with me",
            "Shared with me/Project",
            "Shared with me/Project (old)",
            "Docs/Project (alice@example.com)",
            "Shared with me too/Project (alice@example.com)",
        ] {
            assert!(!is_shared_with_me(own) && !is_shared_root(own), "{own}");
        }
    }

    #[test]
    fn the_beta_mark_follows_the_provider_kind() {
        let nextcloud = remote_with(Some(ProviderKind::Nextcloud), Interval::FifteenSeconds);
        assert_eq!(nextcloud.name, "Remote");
        assert_eq!(
            nextcloud.title(),
            if ProviderKind::Nextcloud.is_beta() {
                "Remote 🧪"
            } else {
                "Remote"
            }
        );
        for kind in [ProviderKind::ProtonDrive, ProviderKind::GDrive] {
            assert!(!kind.is_beta());
            assert_eq!(
                remote_with(Some(kind), Interval::FifteenSeconds).title(),
                "Remote"
            );
        }
        assert_eq!(
            remote_with(None, Interval::FifteenSeconds).title(),
            "Remote"
        );
    }

    #[test]
    fn all_providers_default_to_fifteen_seconds() {
        assert_eq!(
            ProviderKind::ProtonDrive.default_interval(),
            Interval::FifteenSeconds,
        );
        assert_eq!(
            ProviderKind::GDrive.default_interval(),
            Interval::FifteenSeconds,
        );
        assert_eq!(
            ProviderKind::Nextcloud.default_interval(),
            Interval::FifteenSeconds,
        );
    }

    #[test]
    fn user_picking_still_survives_through_the_policy() {
        // No clamping anywhere: whatever the user picks is what we use.
        let r = remote_with(Some(ProviderKind::ProtonDrive), Interval::FiveSeconds);
        assert_eq!(r.policy.interval.duration(), Duration::from_secs(5));
    }

    #[test]
    fn rclone_type_mapping_covers_known_backends() {
        assert_eq!(
            ProviderKind::from_rclone_type("native-proton"),
            Some(ProviderKind::ProtonDrive)
        );
        assert_eq!(
            ProviderKind::from_rclone_type("drive"),
            Some(ProviderKind::GDrive)
        );
        assert_eq!(
            ProviderKind::from_rclone_type("dropbox"),
            Some(ProviderKind::Dropbox)
        );
        assert_eq!(
            ProviderKind::from_rclone_type("onedrive"),
            Some(ProviderKind::OneDrive)
        );
        assert_eq!(
            ProviderKind::from_rclone_type("webdav"),
            Some(ProviderKind::Nextcloud)
        );
        assert_eq!(ProviderKind::from_rclone_type("bogus"), None);
        for vendor in [OWNCLOUD_VENDOR, INFINITE_SCALE_VENDOR] {
            assert_eq!(
                ProviderKind::from_rclone_config("webdav", Some(vendor)),
                Some(ProviderKind::OwnCloud)
            );
        }
        assert_eq!(
            ProviderKind::from_rclone_config("webdav", Some("nextcloud")),
            Some(ProviderKind::Nextcloud)
        );
        for kind in ProviderKind::ALL {
            let vendor = (kind == ProviderKind::OwnCloud).then_some(OWNCLOUD_VENDOR);
            assert_eq!(
                ProviderKind::from_rclone_config(kind.rclone_type(), vendor),
                Some(kind)
            );
        }
    }

    #[test]
    fn proton_drive_skips_stderr_probe() {
        // The native client surfaces rate-limits via its own error paths,
        // so the rclone-stderr tap must never flag a ProtonDrive pass as
        // degraded.
        assert!(!ProviderKind::ProtonDrive.uses_rclone_transport());
        assert!(ProviderKind::GDrive.uses_rclone_transport());
    }
}
