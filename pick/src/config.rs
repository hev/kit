use crate::frequents::{self, Frequent, Table};
use crate::process::Query;
use std::{env, fs, path::PathBuf, process::Command};

pub struct Config {
    pub home: String,
    pub workspace_hosts: std::collections::HashMap<String, Vec<String>>,
    /// A frequent in this folder (`TMUX_SHELL_DIR`, default home) is a
    /// plain shell there: no agent.
    pub shell_dir: String,
    pub user: String,
    pub remote: String,
    pub foreman_command: String,
    /// Typed into the `checkin` session the top row opens; empty hides the row.
    pub checkin_command: String,
    pub checkin_dir: String,
    /// Hides the kill-every-agent and kill-the-server rows.
    pub hide_kill_all: bool,
    /// Hides only the kill-every-agent row.
    pub hide_kill_ai: bool,
    pub remote_label: &'static str,
    pub in_tmux: bool,
    pub scripts: PathBuf,
    pub frequents: Vec<Frequent>,
    /// Front-of-house tables (`TMUX_TABLES`, from config/themes.json): a frequent
    /// in a table's folder opens that table.
    pub tables: Vec<Table>,
    /// Command typed into a fresh project session: `codex`, `claude`, …
    pub agent: String,
    /// The agents ctrl-a cycles through, in order.
    pub agents: Vec<String>,
    /// The agents allowed and cycled in a client context (`TMUX_CLIENT_AGENTS`).
    pub client_agents: Vec<String>,
    /// Starts an agent with no cluster setup (`TMUX_PLAIN_LAUNCHER`,
    /// scripts/plain-agent): project rows open these, never front of house.
    pub plain_launcher: String,
    /// Where the "new session" row starts front of house.
    pub foh_dir: String,
    /// Clients ctrl-o cycles through (`TMUX_CLIENTS`: name, folder).
    pub clients: Vec<Frequent>,
    /// Project rows (`TMUX_FOH_PLACES`: theme name, home folder): each starts
    /// front of house for that theme, `foh-THEME`, in its home.
    pub places: Vec<Frequent>,
    /// Past clients (`TMUX_ARCHIVE`: name, folder), behind the archive row.
    pub archive: Vec<Frequent>,
    /// Theme colors (`TMUX_THEME_COLORS`: name, #hex, from config/themes.json).
    pub colors: Vec<Frequent>,
    /// The hev context's color (`TMUX_HEV_COLOR`).
    pub hev_color: String,
    /// The current client, if any: "new session" starts `foh-NAME` in its
    /// folder, under its own Claude login.
    pub client: Option<String>,
}

/// Where the picker remembers the agent chosen with ctrl-a, so the preference
/// outlives the session that set it without editing scripts/tmux-config.sh.
fn agent_state_path(home: &str) -> PathBuf {
    state_dir(home).join("agent")
}

fn client_state_path(home: &str) -> PathBuf {
    state_dir(home).join("client")
}

/// The remembered client, if it is still in the list.
fn client(home: &str, clients: &[Frequent]) -> Option<String> {
    let name = fs::read_to_string(client_state_path(home))
        .or_else(|_| env::var("HEV_PICK_INITIAL"))
        .ok()?;
    let name = name.trim();
    clients
        .iter()
        .any(|c| c.name == name)
        .then(|| name.to_owned())
}

/// No client, then each client in order, then no client again.
pub fn next_client(clients: &[Frequent], current: Option<&str>) -> Option<String> {
    let next = match current.and_then(|name| clients.iter().position(|c| c.name == name)) {
        None => 0,
        Some(index) => index + 1,
    };
    clients.get(next).map(|c| c.name.clone())
}

/// The picker's state: the agent choice, and the helper's saved results
/// (hosts.tsv, describe.tsv) that it draws from before they are refreshed.
pub fn state_dir(home: &str) -> PathBuf {
    let base = env::var_os("XDG_STATE_HOME")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(home).join(".local/state"))
        .join("tmux-picker");
    match env::var("HEV_PICK_STATE") {
        Ok(key) if key.len() == 24 && key.bytes().all(|b| b.is_ascii_hexdigit()) => base.join(key),
        _ => base,
    }
}

/// The remembered agent, else `TMUX_AGENT`, else the first configured one.
/// A state file holding anything but a bare command is ignored rather than
/// typed into a fresh session.
fn agent(home: &str, agents: &[String]) -> String {
    let remembered = fs::read_to_string(agent_state_path(home))
        .ok()
        .map(|text| text.trim().to_owned())
        .filter(|name| !name.is_empty() && !name.contains(char::is_whitespace));
    remembered.unwrap_or_else(|| {
        value(
            "TMUX_AGENT",
            agents.first().map(String::as_str).unwrap_or("claude"),
        )
    })
}

/// The agent after `current` in the configured order, wrapping around. An
/// agent that is not in the list (a hand-set `TMUX_AGENT`) starts from the top.
pub fn next_agent(agents: &[String], current: &str) -> String {
    let Some(index) = agents.iter().position(|a| a == current) else {
        return agents
            .first()
            .cloned()
            .unwrap_or_else(|| current.to_owned());
    };
    agents[(index + 1) % agents.len()].clone()
}

fn value(key: &str, default: &str) -> String {
    env::var(key)
        .ok()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| default.into())
}

fn normalize(host: &str) -> String {
    host.split('.').next().unwrap_or_default().to_lowercase()
}

pub fn remote_target<'a>(
    hostname: &str,
    desktop: &'a str,
    laptop: &'a str,
    laptop_local: &str,
    host: &'a str,
) -> (&'a str, &'static str) {
    let hostname = normalize(hostname);
    if !desktop.is_empty() && hostname == normalize(desktop) {
        (laptop, "laptop")
    } else if !laptop_local.is_empty() && hostname == normalize(laptop_local) {
        (desktop, "desktop")
    } else {
        (host, "remote")
    }
}

/// Small local registries only: never start a helper or network probe on draw.
fn workspace_hosts(home: &str) -> std::collections::HashMap<String, Vec<String>> {
    let scripts = env::var_os("TMUX_PICKER_SCRIPT_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("/nonexistent/hev-picker"));
    let themes: serde_json::Value = fs::read_to_string(scripts.join("../config/themes.json"))
        .ok()
        .and_then(|s| serde_json::from_str(&s).ok())
        .unwrap_or_default();
    let kit: toml::Value = fs::read_to_string(
        env::var_os("HEV_CONFIG")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from(home).join(".hev/config.toml")),
    )
    .ok()
    .and_then(|s| toml::from_str(&s).ok())
    .unwrap_or(toml::Value::Table(Default::default()));
    let mut result = std::collections::HashMap::new();
    for (name, theme) in themes.as_object().into_iter().flatten() {
        if theme["client"].as_bool() != Some(true) {
            continue;
        }
        let mut hosts: Vec<String> = theme["hosts"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(|h| h.as_str().map(str::to_owned))
            .collect();
        if let Some(host) = theme["execution_host"].as_str() {
            hosts.push(host.into());
        }
        result.insert(name.clone(), hosts);
    }
    if let Some(workspaces) = kit.get("workspaces").and_then(|w| w.as_table()) {
        for (name, w) in workspaces {
            if name == "hev" {
                continue;
            }
            if let Some(hosts) = w.get("hosts").and_then(|h| h.as_array()) {
                result
                    .entry(name.clone())
                    .or_default()
                    .extend(hosts.iter().filter_map(|h| h.as_str().map(str::to_owned)));
            }
        }
    }
    result
}

impl Config {
    // The launcher sources the existing shell config and exports only picker settings.
    // fzf callbacks invoke this binary directly and inherit those settings.
    pub fn load() -> Self {
        let home = value("HOME", "");
        let host = value("TMUX_HOST", "");
        let desktop = value("TMUX_DESKTOP", &host);
        let laptop = value("TMUX_LAPTOP", "");
        let laptop_local = value("TMUX_LAPTOP_LOCAL", &laptop);
        // The launcher exports it, saving a `hostname` call.
        let hostname = env::var("TMUX_HOSTNAME")
            .ok()
            .filter(|h| !h.is_empty())
            .or_else(|| {
                Command::new("hostname")
                    .arg("-s")
                    .query()
                    .ok()
                    .filter(|o| o.status.success())
                    .map(|o| String::from_utf8_lossy(&o.stdout).trim().to_owned())
            })
            .unwrap_or_default();
        let (remote, remote_label) =
            remote_target(&hostname, &desktop, &laptop, &laptop_local, &host);
        let agents: Vec<String> = value("TMUX_AGENTS", "claude codex")
            .split_whitespace()
            .map(str::to_owned)
            .collect();
        let client_agents: Vec<String> = value("TMUX_CLIENT_AGENTS", "")
            .split_whitespace()
            .map(str::to_owned)
            .collect();
        let workspace = value("TMUX_WORKSPACE", &format!("{home}/workspace"));
        let clients = frequents::parse(&value("TMUX_CLIENTS", ""), &home);
        Self {
            workspace_hosts: workspace_hosts(&home),
            client: client(&home, &clients),
            clients,
            places: frequents::parse(&value("TMUX_FOH_PLACES", ""), &home),
            archive: frequents::parse(&value("TMUX_ARCHIVE", ""), &home),
            colors: frequents::parse(&value("TMUX_THEME_COLORS", ""), &home),
            hev_color: value("TMUX_HEV_COLOR", "#B6A0FF"),
            plain_launcher: frequents::expand_home(&value("TMUX_PLAIN_LAUNCHER", ""), &home),
            foh_dir: frequents::expand_home(&value("TMUX_FOH_DIR", &workspace), &home),
            checkin_dir: frequents::expand_home(&value("TMUX_CHECKIN_DIR", &home), &home),
            shell_dir: frequents::expand_home(&value("TMUX_SHELL_DIR", &home), &home),
            user: value("TMUX_USER", &value("USER", "")),
            frequents: frequents::parse(&value("TMUX_FREQUENTS", ""), &home),
            tables: frequents::parse_tables(&value("TMUX_TABLES", ""), &home),
            agent: agent(&home, &agents),
            agents,
            client_agents,
            home,
            remote: remote.into(),
            foreman_command: value("TMUX_FOREMAN_COMMAND", ""),
            checkin_command: value("TMUX_CHECKIN_COMMAND", ""),
            hide_kill_all: !value("TMUX_HIDE_KILL_ALL", "").is_empty(),
            hide_kill_ai: !value("TMUX_HIDE_KILL_AI", "").is_empty(),
            remote_label,
            in_tmux: !value("TMUX", "").is_empty(),
            scripts: env::var_os("TMUX_PICKER_SCRIPT_DIR")
                .map(PathBuf::from)
                .unwrap_or_else(|| PathBuf::from("/nonexistent/hev-picker")),
        }
    }

    /// The harness list for the given client context (`client_agents` when set
    /// and a client is active, otherwise `agents`).
    pub fn agents_for_client(&self, client: Option<&str>) -> &[String] {
        if client.is_some() && !self.client_agents.is_empty() {
            &self.client_agents
        } else {
            &self.agents
        }
    }

    pub fn allows_host(&self, host: &str) -> bool {
        match &self.client {
            Some(client) => self
                .workspace_hosts
                .get(client)
                .is_some_and(|h| h.iter().any(|h| h == host)),
            None => !self
                .workspace_hosts
                .values()
                .any(|h| h.iter().any(|h| h == host)),
        }
    }

    pub fn active_agents(&self) -> &[String] {
        self.agents_for_client(self.client.as_deref())
    }

    /// The harness that will actually launch for `client`: `self.agent` if
    /// permitted for that context, otherwise the first permitted harness.
    pub fn agent_for_client(&self, client: Option<&str>) -> &str {
        let allowed = self.agents_for_client(client);
        if allowed.iter().any(|a| a == &self.agent) {
            &self.agent
        } else {
            allowed.first().map(String::as_str).unwrap_or(&self.agent)
        }
    }

    pub fn effective_agent(&self) -> &str {
        self.agent_for_client(self.client.as_deref())
    }

    /// Remember `agent` as the preference for this and later pickers. A state
    /// file that cannot be written is not worth failing the picker over, so the
    /// choice still applies to the running picker.
    pub fn set_agent(&mut self, agent: String) {
        let path = agent_state_path(&self.home);
        if let Some(parent) = path.parent() {
            let _ = fs::create_dir_all(parent);
        }
        let _ = fs::write(&path, format!("{agent}\n"));
        self.agent = agent;
    }

    /// Like `set_agent`, for the current client; `None` clears it.
    pub fn set_client(&mut self, client: Option<String>) {
        let path = client_state_path(&self.home);
        if let Some(parent) = path.parent() {
            let _ = fs::create_dir_all(parent);
        }
        let _ = fs::write(&path, format!("{}\n", client.as_deref().unwrap_or("")));
        self.client = client;
    }

    /// The client a session is for: a `foh-NAME` session, or one opened
    /// in (or under) its folder.
    pub fn session_client(&self, session: &str, path: &str) -> Option<&Frequent> {
        self.clients.iter().find(|c| {
            let folder = c.path.trim_end_matches('/');
            frequents::belongs_to(session, &format!("foh-{}", c.name))
                || path == folder
                || path
                    .strip_prefix(folder)
                    .is_some_and(|rest| rest.starts_with('/'))
        })
    }

    /// The context the list, the wall and clear tmux are scoped to: the
    /// current client, else your own (`foh-hev`'s `hev`).
    pub fn context(&self) -> &str {
        self.client
            .as_deref()
            .unwrap_or_else(|| frequents::FOH_BASE.trim_start_matches("foh-"))
    }

    /// Whether a session is in the current context: the current client's,
    /// or with no client, one that belongs to none.
    pub fn in_context(&self, session: &str, path: &str) -> bool {
        self.session_client(session, path) == self.current_client()
    }

    /// A theme's color as #hex, if it has one.
    pub fn theme_color(&self, theme: &str) -> Option<&str> {
        self.colors
            .iter()
            .find(|c| c.name == theme)
            .map(|c| c.path.as_str())
    }

    /// The current context's color: the client's, else hev's.
    pub fn context_color(&self) -> &str {
        self.client
            .as_deref()
            .and_then(|c| self.theme_color(c))
            .unwrap_or(&self.hev_color)
    }

    /// The current client's entry.
    pub fn current_client(&self) -> Option<&Frequent> {
        let name = self.client.as_deref()?;
        self.clients.iter().find(|c| c.name == name)
    }

    /// The command typed into a fresh project session: the agent, through
    /// the plain launcher when there is one.
    pub fn project_command(&self) -> String {
        if self.plain_launcher.is_empty() {
            self.agent.clone()
        } else {
            format!(
                "{} {}",
                crate::ui::shell_quote(&self.plain_launcher),
                self.agent
            )
        }
    }

    pub fn ssh_destination(&self) -> String {
        if self.remote.contains('@') || self.user.is_empty() {
            self.remote.clone()
        } else {
            format!("{}@{}", self.user, self.remote)
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cycling_wraps_and_recovers_from_an_unlisted_agent() {
        let agents: Vec<String> = ["claude", "codex"].iter().map(|s| s.to_string()).collect();
        assert_eq!(next_agent(&agents, "claude"), "codex");
        assert_eq!(next_agent(&agents, "codex"), "claude");
        assert_eq!(next_agent(&agents, "aider"), "claude");
        assert_eq!(next_agent(&[], "aider"), "aider");
    }

    #[test]
    fn client_agents_clamp_and_cycle_without_personal_harnesses() {
        let mut cfg = Config::load();
        cfg.agents = vec!["hev".into(), "agy".into(), "claude".into()];
        cfg.client_agents = vec!["claude".into(), "hev".into()];
        cfg.agent = "agy".into();
        cfg.client = None;
        assert_eq!(cfg.effective_agent(), "agy");
        assert_eq!(cfg.agent_for_client(Some("bcc")), "claude");

        cfg.client = Some("bcc".into());
        assert_eq!(cfg.effective_agent(), "claude");
        assert_eq!(
            next_agent(cfg.active_agents(), cfg.effective_agent()),
            "hev"
        );
        cfg.agent = "hev".into();
        assert_eq!(cfg.effective_agent(), "hev");
        assert_eq!(
            next_agent(cfg.active_agents(), cfg.effective_agent()),
            "claude"
        );
    }

    #[test]
    fn client_cycle_passes_through_none() {
        let clients = frequents::parse("bcc /a\nacme /b\n", "/h");
        assert_eq!(next_client(&clients, None).as_deref(), Some("bcc"));
        assert_eq!(next_client(&clients, Some("bcc")).as_deref(), Some("acme"));
        assert_eq!(next_client(&clients, Some("acme")), None);
        assert_eq!(next_client(&clients, Some("gone")).as_deref(), Some("bcc"));
        assert_eq!(next_client(&[], None), None);
    }

    #[test]
    fn detects_both_machines_and_unknown_hosts() {
        assert_eq!(
            remote_target("DESKTOP.local", "desktop", "laptop-1", "laptop", "desktop"),
            ("laptop-1", "laptop")
        );
        assert_eq!(
            remote_target("Laptop", "desktop", "laptop-1", "laptop", "desktop"),
            ("desktop", "desktop")
        );
        assert_eq!(
            remote_target("other", "desktop", "laptop-1", "laptop", "fallback"),
            ("fallback", "remote")
        );
        assert_eq!(remote_target("", "", "", "", ""), ("", "remote"));
    }
}
