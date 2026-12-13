//! Projects the picker keeps a door to: a fresh tmux session in the folder
//! with the configured agent running. The list comes from `TMUX_FREQUENTS` in
//! scripts/tmux-config.sh for now; it could later be derived from hev kit or
//! the session traces.

/// A project with a standing shortcut in the picker.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Frequent {
    pub name: String,
    pub path: String,
}

pub fn expand_home(path: &str, home: &str) -> String {
    if path == "~" {
        home.into()
    } else if let Some(rest) = path.strip_prefix("~/") {
        format!("{home}/{rest}")
    } else {
        path.into()
    }
}

/// One project per line: the session name, whitespace, then the folder, which
/// may itself contain spaces. Blank lines and `#` comments are skipped, and a
/// name listed twice keeps its first folder. Order is the picker's order.
pub fn parse(text: &str, home: &str) -> Vec<Frequent> {
    let mut frequents: Vec<Frequent> = Vec::new();
    for line in text.lines() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let Some((name, path)) = line.split_once(char::is_whitespace) else {
            continue;
        };
        let path = path.trim();
        if path.is_empty() || frequents.iter().any(|f| f.name == name) {
            continue;
        }
        frequents.push(Frequent {
            name: name.into(),
            path: expand_home(path, home),
        });
    }
    frequents
}

/// A reception theme whose project shortcut opens a numbered session.
/// `TMUX_TABLES` lists its folder claims
/// from config/themes.json: name, icon, then a folder the theme claims.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Table {
    pub theme: String,
    pub icon: String,
    pub path: String,
}

impl Table {
    /// Reception sessions use the same names on every host.
    pub fn session(&self) -> String {
        format!("foh-{}", self.theme)
    }
}

/// The name a new front-of-house session takes, numbered after the first:
/// reception-agent's own personal FOH, `foh-hev`.
pub const FOH_BASE: &str = "foh-hev";

/// The front-of-house mark: a waiter's cloche, Material Design's room-service
/// glyph (Nerd Font U+F088D).
pub const FOH_ICON: &str = "\u{f088d}";

/// An autonomous host (mini, oven): Font Awesome's server glyph (U+F233).
pub const HOST_ICON: &str = "\u{f233}";

pub fn launcher() -> Option<String> {
    std::env::var("TMUX_FOH_LAUNCHER")
        .ok()
        .filter(|s| !s.is_empty())
}

pub fn parse_tables(text: &str, home: &str) -> Vec<Table> {
    text.lines()
        .filter_map(|line| {
            let mut parts = line.trim().splitn(3, char::is_whitespace);
            let (theme, icon, path) = (parts.next()?, parts.next()?, parts.next()?.trim());
            (!theme.is_empty() && !icon.is_empty() && !path.is_empty()).then(|| Table {
                theme: theme.into(),
                icon: icon.into(),
                path: expand_home(path, home),
            })
        })
        .collect()
}

/// The table a frequent belongs to, by folder: the theme of the same name if
/// several claim it, else the first listed. A frequent no theme claims
/// (shell) stays a plain agent session.
pub fn table_for<'a>(frequent: &Frequent, tables: &'a [Table]) -> Option<&'a Table> {
    let claim = |t: &&Table| t.path.trim_end_matches('/') == frequent.path.trim_end_matches('/');
    tables
        .iter()
        .filter(claim)
        .find(|t| t.theme == frequent.name)
        .or_else(|| tables.iter().find(claim))
}

/// The table a session is, if it is one: `fd-THEME` for a listed theme, or a
/// personal FOH session `foh-THEME`, `foh-THEME-2`, `foh-THEME-auth`.
pub fn table_named<'a>(session: &str, tables: &'a [Table]) -> Option<&'a Table> {
    if let Some(theme) = session.strip_prefix("fd-") {
        return tables.iter().find(|t| t.theme == theme);
    }
    let rest = session.strip_prefix("foh-")?;
    tables
        .iter()
        .find(|t| t.theme == rest)
        .or_else(|| tables.iter().find(|t| belongs_to(rest, &t.theme)))
}

/// Several sessions on one project at once is the expected shape, so every
/// open starts a new session: the plain name while it is free, then `-2`,
/// `-3`, …
pub fn next_session_name(name: &str, mut taken: impl FnMut(&str) -> bool) -> String {
    let mut candidate = name.to_owned();
    let mut n = 1;
    while taken(&candidate) {
        n += 1;
        candidate = format!("{name}-{n}");
    }
    candidate
}

/// Whether a tmux session is one of a project's: the plain name, a numbered
/// `name-2`, or a named `name-auth`.
pub fn belongs_to(session: &str, name: &str) -> bool {
    session == name
        || session
            .strip_prefix(name)
            .and_then(|rest| rest.strip_prefix('-'))
            .is_some_and(|suffix| !suffix.is_empty())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_names_folders_with_spaces_comments_and_duplicates() {
        let text = "# frequents\n\nbcc   ~/workspace/bristlecone\nhs\t~/workspace/hevmind strategy \nbcc  /elsewhere\nlonely\nshell ~\n";
        assert_eq!(
            parse(text, "/home/me"),
            vec![
                Frequent {
                    name: "bcc".into(),
                    path: "/home/me/workspace/bristlecone".into()
                },
                Frequent {
                    name: "hs".into(),
                    path: "/home/me/workspace/hevmind strategy".into()
                },
                Frequent {
                    name: "shell".into(),
                    path: "/home/me".into()
                },
            ]
        );
        assert!(parse("", "/home/me").is_empty());
    }

    #[test]
    fn frequents_find_their_table_by_folder() {
        let tables = parse_tables(
            "kit ⚙ ~/workspace/kit\nkit ⚙ ~/workspace/dots\nlyr ≋ ~/workspace/my lyr\ntest ◇ ~/workspace/kit\nbroken ✗\n",
            "/h",
        );
        assert_eq!(tables.len(), 4);
        assert_eq!(tables[2].path, "/h/workspace/my lyr");
        let frequent = |name: &str, path: &str| Frequent {
            name: name.into(),
            path: path.into(),
        };
        let theme = |f: &Frequent| table_for(f, &tables).map(|t| t.theme.clone());
        assert_eq!(
            theme(&frequent("kit", "/h/workspace/kit")).as_deref(),
            Some("kit")
        );
        assert_eq!(
            theme(&frequent("test", "/h/workspace/kit/")).as_deref(),
            Some("test")
        );
        assert_eq!(
            theme(&frequent("dots", "/h/workspace/dots")).as_deref(),
            Some("kit")
        );
        assert_eq!(theme(&frequent("shell", "/h/shell")), None);
        // Reception naming is the same with or without a personal launcher.
        let prefix = "foh";
        assert_eq!(tables[1].session(), format!("{prefix}-kit"));
        assert_eq!(
            table_named("fd-lyr", &tables).map(|t| t.icon.as_str()),
            Some("≋")
        );
        assert!(table_named("lyr", &tables).is_none());
        assert_eq!(
            table_named("foh-lyr", &tables).map(|t| t.theme.as_str()),
            Some("lyr")
        );
        assert_eq!(
            table_named("foh-lyr-3", &tables).map(|t| t.theme.as_str()),
            Some("lyr")
        );
        assert!(table_named("foh-hev", &tables).is_none());
    }

    #[test]
    fn numbers_further_sessions_and_recognises_them() {
        let open = ["bcc", "bcc-2", "bcc-auth"];
        assert_eq!(next_session_name("bcc", |s| open.contains(&s)), "bcc-3");
        assert_eq!(next_session_name("lyr", |s| open.contains(&s)), "lyr");
        assert!(belongs_to("bcc", "bcc"));
        assert!(belongs_to("bcc-12", "bcc"));
        assert!(belongs_to("bcc-auth", "bcc"));
        assert!(!belongs_to("bcc-", "bcc"));
        assert!(!belongs_to("bccd", "bcc"));
        assert!(!belongs_to("reception-bcc", "bcc"));
    }
}
