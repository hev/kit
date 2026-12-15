use crate::process::Query;
use crate::{config::Config, frequents};
use std::{
    collections::{BTreeMap, HashMap, HashSet},
    io,
    process::{Command, Stdio},
    thread,
    time::{SystemTime, UNIX_EPOCH},
};

pub const DIM: &str = "\x1b[2m";
pub const RESET: &str = "\x1b[0m";
pub const GREEN: &str = "\x1b[32m";
pub const RED: &str = "\x1b[1;31m";
pub const BLUE: &str = "\x1b[34m";
pub const MAGENTA: &str = "\x1b[35m";
pub const CYAN: &str = "\x1b[36m";
pub const YELLOW: &str = "\x1b[33m";
/// Antigravity's badge: bright blue, apart from the path blue.
pub const BRIGHT_BLUE: &str = "\x1b[94m";
/// hev kit's badge: the hev lavender (TMUX_HEV_COLOR's default).
pub const LAVENDER: &str = "\x1b[38;2;182;160;255m";

/// A 24-bit foreground escape for a #RRGGBB color; empty if it doesn't parse.
pub fn fg(hex: &str) -> String {
    let hex = hex.trim_start_matches('#');
    let channel = |i: usize| {
        hex.get(i..i + 2)
            .and_then(|c| u8::from_str_radix(c, 16).ok())
    };
    match (hex.len(), channel(0), channel(2), channel(4)) {
        (6, Some(r), Some(g), Some(b)) => format!("\x1b[38;2;{r};{g};{b}m"),
        _ => String::new(),
    }
}

// One query supplies every session, pane root, FOH tag and active working
// directory. The path stays last: it is the one field that may hold anything.
pub const PANE_FORMAT: &str = "#{session_id}\x1f#{session_name}\x1f#{session_attached}\x1f#{session_last_attached}\x1f#{window_active}\x1f#{pane_active}\x1f#{pane_pid}\x1f#{@peers-role}\x1f#{pane_current_path}";

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Agents {
    pub claude: bool,
    pub codex: bool,
    pub pi: bool,
    /// Antigravity CLI (`agy`).
    pub agy: bool,
    /// hev kit's own harness (`hev kit`).
    pub hev: bool,
}

impl Agents {
    fn merge(&mut self, other: Self) {
        self.claude |= other.claude;
        self.codex |= other.codex;
        self.pi |= other.pi;
        self.agy |= other.agy;
        self.hev |= other.hev;
    }

    pub fn badge(self) -> String {
        let mut badge = String::new();
        if self.claude {
            badge.push_str(&format!("{MAGENTA}claude{RESET} "));
        }
        if self.codex {
            badge.push_str(&format!("{YELLOW}codex{RESET} "));
        }
        if self.pi {
            badge.push_str(&format!("{CYAN}pi{RESET} "));
        }
        if self.agy {
            badge.push_str(&format!("{BRIGHT_BLUE}agy{RESET} "));
        }
        if self.hev {
            badge.push_str(&format!("{LAVENDER}hev{RESET} "));
        }
        if badge.is_empty() {
            badge = format!("{DIM}—{RESET} ");
        }
        badge
    }
}

#[derive(Default)]
pub struct ProcessTree {
    children: HashMap<u32, Vec<u32>>,
    agents: HashMap<u32, Agents>,
    pub ai_count: usize,
}

fn basename(command: &str) -> &str {
    command.rsplit('/').next().unwrap_or(command)
}

/// `hev kit` (also `hev -w NAME kit`): the first word after hev's global
/// flags is the subcommand. `hev peers runtime claude` is a launcher, not hev's
/// harness; its claude child carries the claude badge.
fn is_hev_kit<'a>(mut words: impl Iterator<Item = &'a str>) -> bool {
    while let Some(word) = words.next() {
        match word {
            "-w" | "--workspace" => {
                words.next();
            }
            flag if flag.starts_with('-') => {}
            subcommand => return subcommand == "kit",
        }
    }
    false
}

fn classify(command: &str) -> (Agents, bool) {
    // Inspect the executable (or Node CLI entry point), not arbitrary arguments:
    // an editor, a shell command, or this picker mentioning "codex" is not Codex.
    let mut words = command.split_whitespace();
    let executable = basename(words.next().unwrap_or_default());
    let hev = matches!(executable, "hev" | "hev-bin") && is_hev_kit(words.clone());
    let entry = if matches!(executable, "node" | "nodejs" | "bun") {
        words
            .find(|word| !word.starts_with('-'))
            .unwrap_or_default()
    } else {
        ""
    };
    let agents = Agents {
        claude: executable == "claude"
            || entry.contains("/@anthropic-ai/claude-code/")
            || basename(entry) == "claude",
        codex: executable == "codex" || matches!(basename(entry), "codex" | "codex.js"),
        // PI runs as its own CLI or the upstream Node entry point.
        pi: executable == "pi"
            || basename(entry) == "pi"
            || entry.contains("/@earendil-works/pi-coding-agent/"),
        agy: executable == "agy",
        hev,
    };
    // Count native CLI processes once; their Node launchers share the same badge.
    let kill_target = matches!(executable, "claude" | "codex" | "openclaw-gateway");
    (agents, kill_target)
}

impl ProcessTree {
    pub fn parse(output: &str) -> Self {
        let mut tree = Self::default();
        for line in output.lines() {
            let line = line.trim_start();
            let Some((pid, rest)) = line.split_once(char::is_whitespace) else {
                continue;
            };
            let Some((parent, command)) = rest.trim_start().split_once(char::is_whitespace) else {
                continue;
            };
            let (Ok(pid), Ok(parent)) = (pid.parse(), parent.parse()) else {
                continue;
            };
            let (agents, kill_target) = classify(command.trim_start());
            tree.children.entry(parent).or_default().push(pid);
            tree.agents.insert(pid, agents);
            tree.ai_count += usize::from(kill_target);
        }
        tree
    }

    pub fn for_panes(&self, roots: &[u32]) -> Agents {
        let mut agents = Agents::default();
        let mut queue = roots.to_vec();
        let mut visited = HashSet::new();
        while let Some(pid) = queue.pop() {
            if !visited.insert(pid) {
                continue;
            }
            if let Some(found) = self.agents.get(&pid) {
                agents.merge(*found);
            }
            if let Some(children) = self.children.get(&pid) {
                queue.extend(children);
            }
        }
        agents
    }
}

#[derive(Debug)]
pub struct Session {
    pub id: String,
    pub name: String,
    pub attached: bool,
    pub last_attached: u64,
    pub path: String,
    pub pane_pids: Vec<u32>,
    pub agents: Agents,
    /// Front of house: in peers as an intake for back of house
    /// (`@peers-role foh`, which reception-agent sets on every session it starts).
    pub foh: bool,
}

/// What a live session is about, from its conversation (tmux-picker-data.py
/// describe): the harness's title and the last prompt typed into it
/// (else the sentence that started it).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Description {
    pub title: String,
    pub sentence: String,
}

pub fn parse_panes(output: &str) -> Vec<Session> {
    let mut sessions = BTreeMap::new();
    for line in output.lines() {
        let fields: Vec<_> = line.splitn(9, '\x1f').collect();
        if fields.len() != 9 || !fields[0].starts_with('$') {
            continue;
        }
        let session = sessions
            .entry(fields[1].to_owned())
            .or_insert_with(|| Session {
                id: fields[0].into(),
                name: fields[1].into(),
                attached: fields[2].parse::<u32>().unwrap_or(0) > 0,
                last_attached: fields[3].parse().unwrap_or(0),
                path: fields[8].into(),
                pane_pids: Vec::new(),
                agents: Agents::default(),
                foh: fields[7] == "foh",
            });
        if let Ok(pid) = fields[6].parse() {
            session.pane_pids.push(pid);
        }
        if fields[4] == "1" && fields[5] == "1" {
            session.path = fields[8].into();
        }
    }
    sessions.into_values().collect()
}

pub struct Snapshot {
    pub sessions: Vec<Session>,
    pub ai_count: usize,
}

/// One `tmux list-panes -a` in `format` beside one process table. No running
/// tmux server is a normal empty pane list; an unreadable process table is not.
pub fn query_panes(format: &str) -> io::Result<(String, ProcessTree)> {
    // Both subprocess counts stay constant as sessions/process trees grow.
    let (panes, processes) = thread::scope(|scope| {
        let panes = scope.spawn(|| {
            Command::new("tmux")
                .args(["list-panes", "-a", "-F", format])
                .stderr(Stdio::null())
                .query()
        });
        let processes = crate::procs::table();
        (panes.join().expect("tmux collector panicked"), processes)
    });
    let panes = panes?;
    let processes = processes?;
    Ok((
        String::from_utf8_lossy(&panes.stdout).into_owned(),
        ProcessTree::parse(&processes),
    ))
}

impl Snapshot {
    pub fn collect() -> io::Result<Self> {
        let (panes, tree) = query_panes(PANE_FORMAT)?;
        let mut sessions = parse_panes(&panes);
        for session in &mut sessions {
            session.agents = tree.for_panes(&session.pane_pids);
        }
        Ok(Self {
            sessions,
            ai_count: tree.ai_count,
        })
    }

    /// The list. Not `fresh`, session descriptions come from the last saved
    /// check, so the first draw waits on nothing; fzf then reloads fresh.
    pub fn items(&self, config: &Config, fresh: bool) -> Vec<Item> {
        let descriptions = if self.sessions.is_empty() {
            HashMap::new()
        } else {
            crate::history::describe(config, fresh)
        };
        self.items_at(
            config,
            &descriptions,
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_secs(),
        )
    }

    /// The current context's sessions: a client's, or with no client the
    /// ones that belong to none. The list, the wall and clear tmux see only these.
    pub fn in_context(&self, config: &Config) -> Vec<&Session> {
        self.sessions
            .iter()
            .filter(|s| config.in_context(&s.name, &s.path))
            .collect()
    }

    fn items_at(
        &self,
        config: &Config,
        descriptions: &HashMap<String, Description>,
        now: u64,
    ) -> Vec<Item> {
        let mut items = Vec::new();
        let shown = self.in_context(config);
        let context = display_text(config.context());
        // First, so the cursor starts on it: from a phone, "how is it going"
        // is the reason to open the picker, and Enter alone should answer it.
        if !config.checkin_command.is_empty() {
            let note = if self.sessions.iter().any(|s| s.name == CHECKIN) {
                "resume the check-in"
            } else {
                "what's running, what needs me"
            };
            items.push(Item::new(
                "checkin",
                format!("  ☎  check in          {DIM}{note}{RESET}"),
            ));
        }
        // Front of house is one row: a fresh FOH session that knows the
        // cluster and routes the work. Every other row is a plain session.
        if frequents::launcher().is_some() {
            let open = shown.iter().filter(|s| s.foh).count();
            let place = match &config.client {
                Some(client) => format!("{client} · {}", config.effective_agent()),
                None => config.effective_agent().to_owned(),
            };
            let note = match open {
                0 => format!("front of house · {place}"),
                n => format!("front of house · {place} · {n} open"),
            };
            items.push(Item::new(
                "foh-new",
                format!(
                    "  {accent}{}{RESET}  {:<18} {accent}{note}{RESET}",
                    frequents::FOH_ICON,
                    "new session",
                    accent = fg(config.context_color()),
                ),
            ));
        }
        // A client context has no plain rows (shell): its work goes through
        // the client's front of house.
        let frequents = if config.client.is_some() {
            &[][..]
        } else {
            &config.frequents[..]
        };
        for frequent in frequents {
            let open = shown
                .iter()
                .filter(|s| frequents::belongs_to(&s.name, &frequent.name))
                .count();
            let table = frequents::table_for(frequent, &config.tables);
            let note = match (table, open) {
                // No personal launcher (the mini): open reception for this theme.
                (Some(table), _) if frequents::launcher().is_none() => {
                    let session = table.session();
                    if self.sessions.iter().any(|s| s.name == session) {
                        session
                    } else {
                        format!("{session} · new")
                    }
                }
                (_, 0) => config.agent.clone(),
                (_, n) => format!("{} · {n} open", config.agent),
            };
            let note = if frequent.path == config.shell_dir {
                match open {
                    0 => "shell".to_owned(),
                    n => format!("shell · {n} open"),
                }
            } else if config.plain_launcher.is_empty() {
                note
            } else {
                format!("plain {note}")
            };
            let icon = if frequent.path == config.shell_dir {
                "⚡"
            } else {
                table.map_or("✦", |t| t.icon.as_str())
            };
            items.push(Item::new(
                &format!("freq:{}", frequent.name),
                format!(
                    "  {icon}  {:<18} {DIM}{note:<22}{RESET} {BLUE}{}{RESET}",
                    display_text(&frequent.name),
                    display_text(&home_path(&frequent.path, &config.home))
                ),
            ));
        }
        // Project rows (TMUX_FOH_PLACES, laptop, hev context only): front of
        // house for one theme, foh-THEME in its home, with the theme's icon.
        if frequents::launcher().is_some() && config.client.is_none() {
            for place in &config.places {
                let base = format!("foh-{}", place.name);
                let open = shown
                    .iter()
                    .filter(|s| frequents::belongs_to(&s.name, &base))
                    .count();
                let icon = config
                    .tables
                    .iter()
                    .find(|t| t.theme == place.name)
                    .map_or("✦", |t| t.icon.as_str());
                let note = match open {
                    0 => format!("front of house · {}", config.agent),
                    n => format!("front of house · {} · {n} open", config.agent),
                };
                let color = fg(config.theme_color(&place.name).unwrap_or_default());
                items.push(Item::new(
                    &format!("place:{}", place.name),
                    format!(
                        "  {color}{icon}{RESET}  {color}{:<18}{RESET} {DIM}{note:<22}{RESET} {color}{}{RESET}",
                        display_text(&place.name),
                        display_text(&home_path(&place.path, &config.home))
                    ),
                ));
            }
        }
        // The clients: a row per active client that starts a FOH session
        // for it (foh-NAME in its folder, under its own login), then new
        // client and the archive. ctrl-o switches the context; in a client's
        // context its own row is the "new session" above.
        if frequents::launcher().is_some() && config.client.is_none() {
            items.push(Item::new(
                "separator",
                format!("{DIM}  ── workspaces ──{RESET}"),
            ));
            for client in &config.clients {
                if config.client.as_deref() == Some(client.name.as_str()) {
                    continue;
                }
                let open = self
                    .sessions
                    .iter()
                    .filter(|s| {
                        s.foh
                            && config
                                .session_client(&s.name, &s.path)
                                .is_some_and(|c| c.name == client.name)
                    })
                    .count();
                let icon = config
                    .tables
                    .iter()
                    .find(|t| t.theme == client.name)
                    .map_or("▲", |t| t.icon.as_str());
                let client_agent = config.agent_for_client(Some(&client.name));
                let note = match open {
                    0 => format!("new session · {client_agent}"),
                    n => format!("new session · {client_agent} · {n} open"),
                };
                let color = fg(config.theme_color(&client.name).unwrap_or_default());
                items.push(Item::new(
                    &format!("client:{}", client.name),
                    format!(
                        "  {color}{icon}{RESET}  {color}{:<18}{RESET} {DIM}{note:<22}{RESET} {color}{}{RESET}",
                        display_text(&client.name),
                        display_text(&home_path(&client.path, &config.home))
                    ),
                ));
            }
            items.push(Item::new(
                "new-client",
                format!(
                    "  +  {:<18} {DIM}set up a workspace with a session{RESET}",
                    "new workspace"
                ),
            ));
            if !config.archive.is_empty() {
                let names: Vec<&str> = config.archive.iter().map(|c| c.name.as_str()).collect();
                items.push(Item::new(
                    "archive",
                    format!(
                        "  ▤  {:<18} {DIM}past workspaces · {}{RESET}",
                        "archive",
                        names.join(" · ")
                    ),
                ));
            }
        }
        // The agent wall shows everything across all workspaces plus BOH runs.
        let agents = self
            .sessions
            .iter()
            .filter(|s| s.agents != Agents::default())
            .count();
        let note = match agents {
            0 => "all · no local agents".to_owned(),
            1 => "all · 1 local agent".to_owned(),
            n => format!("all · {n} local agents"),
        };
        items.push(Item::new(
            "wall",
            format!("  ▦  {:<18} {DIM}{note} · ctrl-w{RESET}", "agent wall"),
        ));
        items.push(Item::new(
            "resume",
            format!(
                "  ↻  {:<18} {DIM}saved Claude / Codex history{RESET}",
                "resume…"
            ),
        ));
        if self.ai_count > 0 && !config.hide_kill_all && !config.hide_kill_ai {
            items.push(Item::new(
                "kill-ai",
                format!(
                    "{RED}  🔪 KILL AI   Terminate {} AI process(es){RESET}",
                    self.ai_count
                ),
            ));
        }
        if !shown.is_empty() {
            if !config.hide_kill_all {
                items.push(Item::new(
                    "kill-tmux",
                    format!(
                        "  ✕  {:<18} {DIM}kill all {} {context} session(s) · ctrl-l{RESET}",
                        "clear tmux",
                        shown.len()
                    ),
                ));
            }
            items.push(Item::new(
                "separator",
                format!("{DIM}  ── running · {context} ──{RESET}"),
            ));
            // Most recently used first: the one you just left is the likeliest
            // one to go back to.
            let mut sessions = shown;
            sessions.sort_by(|a, b| {
                b.last_attached
                    .cmp(&a.last_attached)
                    .then(a.name.cmp(&b.name))
            });
            for session in sessions {
                let status = if session.attached {
                    format!("{GREEN}●{RESET}")
                } else {
                    "○".into()
                };
                let age = if session.last_attached == 0 {
                    "-".into()
                } else {
                    time_ago(now.saturating_sub(session.last_attached))
                };
                let path = display_text(&home_path(&session.path, &config.home));
                // A project's FOH shows its theme's icon in its color; other
                // FOH the cloche in the context's color.
                let table = frequents::table_named(&session.name, &config.tables);
                let color = table
                    .and_then(|t| config.theme_color(&t.theme))
                    .map(fg)
                    .unwrap_or_default();
                let icon = match (table, session.foh) {
                    (Some(t), _) => format!("{color}{}{RESET}", t.icon),
                    (None, true) => format!(
                        "{}{}{RESET}",
                        fg(config.context_color()),
                        frequents::FOH_ICON
                    ),
                    (None, false) => "⬡".to_owned(),
                };
                let folder = if color.is_empty() {
                    BLUE.to_owned()
                } else {
                    color.clone()
                };
                let name = format!("{:<18}", display_text(&session.name));
                let name = if color.is_empty() {
                    name
                } else {
                    format!("{color}{name}{RESET}")
                };
                let mut display = format!(
                    "  {icon}  {name} {status} {age:<7}  {}{folder}{path}{RESET}",
                    session.agents.badge()
                );
                if let Some(line) = descriptions.get(&session.id).and_then(Description::line) {
                    display.push_str(&format!("\n        {line}"));
                }
                items.push(Item::new(&session.id, display));
            }
        }
        if !config.remote.is_empty()
            && std::env::var("TMUX_STATUS_HOSTS")
                .unwrap_or_default()
                .trim()
                .is_empty()
        {
            items.push(Item::new(
                "separator",
                format!("{DIM}  ── remote ──{RESET}"),
            ));
            items.push(Item::new(
                "floor",
                format!(
                    "  ⬢  the floor         {DIM}what the factories are doing · ctrl-f from anywhere{RESET}"
                ),
            ));
            if !config.foreman_command.is_empty() {
                items.push(Item::new(
                    "foreman",
                    format!(
                        "  ⬢  the foreman       {DIM}talk to the foreman · ctrl-g from anywhere{RESET}"
                    ),
                ));
            }
            items.push(Item::new(
                "remote",
                format!(
                    "  →  REMOTE    Connect to {} ({})",
                    config.remote_label,
                    display_text(&config.remote)
                ),
            ));
        }
        items
    }
}

impl Description {
    /// The second line of a running session's row: the title in plain text,
    /// then the last prompt, dimmed.
    pub fn line(&self) -> Option<String> {
        let title = display_text(&self.title);
        let sentence = display_text(&self.sentence);
        match (title.is_empty(), sentence.is_empty()) {
            (true, true) => None,
            (false, true) => Some(title),
            (true, false) => Some(format!("{DIM}{sentence}{RESET}")),
            // A title that is only the prompt again (Codex names an unnamed
            // thread after its first message) says it once.
            (false, false)
                if sentence.starts_with(&title)
                    || title.starts_with(sentence.trim_end_matches('…')) =>
            {
                Some(format!("{DIM}{sentence}{RESET}"))
            }
            (false, false) => Some(format!("{title} {DIM}· {sentence}{RESET}")),
        }
    }
}

/// The tmux session the check-in row opens and resumes.
pub const CHECKIN: &str = "checkin";

pub struct Item {
    pub key: String,
    pub display: String,
}

impl Item {
    pub fn new(key: &str, display: String) -> Self {
        Self {
            key: key.into(),
            display,
        }
    }
}

/// With keys, for fzf: `key<TAB>display`, NUL-separated (fzf --read0), so
/// a running session's row can carry its description on a second line.
pub fn render(items: &[Item], with_keys: bool) -> String {
    let mut out = String::new();
    for item in items {
        if with_keys {
            out.push_str(&item.key);
            out.push('\t');
        }
        out.push_str(&item.display);
        out.push(if with_keys { '\0' } else { '\n' });
    }
    out
}

// Keep user-controlled names and paths on one row without terminal escapes.
pub fn display_text(value: &str) -> String {
    value
        .chars()
        .map(|c| if c.is_control() { '�' } else { c })
        .collect()
}

pub fn home_path(path: &str, home: &str) -> String {
    if !home.is_empty()
        && (path == home
            || path
                .strip_prefix(home)
                .is_some_and(|rest| rest.starts_with('/')))
    {
        format!("~{}", &path[home.len()..])
    } else {
        path.into()
    }
}

pub fn time_ago(seconds: u64) -> String {
    match seconds {
        0..60 => "now".into(),
        60..3600 => format!("{}m ago", seconds / 60),
        3600..86400 => format!("{}h ago", seconds / 3600),
        _ => format!("{}d ago", seconds / 86400),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn traverses_all_panes_nested_shells_and_cycles() {
        let tree = ProcessTree::parse(
            "10 1 /bin/zsh\n11 10 /bin/bash\n12 11 /usr/bin/node /opt/lib/@openai/codex/bin/codex.js\n13 12 /opt/bin/codex --resume\n20 1 /bin/zsh\n21 20 claude -c\n22 21 /bin/sh\n21 22 claude -c\n99 1 claude --other-session\n",
        );
        assert_eq!(
            tree.for_panes(&[10, 20]),
            Agents {
                claude: true,
                codex: true,
                ..Agents::default()
            }
        );
        assert_eq!(
            tree.for_panes(&[10]),
            Agents {
                claude: false,
                codex: true,
                ..Agents::default()
            }
        );
        assert_eq!(tree.for_panes(&[500]), Agents::default());
    }

    #[test]
    fn excludes_mentions_helpers_and_desktop_apps() {
        for command in [
            "/bin/sh -c echo /bin/codex",
            "vim /tmp/claude",
            "codex-code-mode-host",
            "/Applications/Claude.app/Contents/MacOS/Claude",
        ] {
            assert_eq!(classify(command), (Agents::default(), false), "{command}");
        }
        assert_eq!(
            classify("/opt/homebrew/bin/node /Users/me/node_modules/@earendil-works/pi-coding-agent/dist/cli.js").0,
            Agents {
                pi: true,
                ..Agents::default()
            }
        );
        assert!(classify("pi --continue").0.pi);
        assert_eq!(classify("vim notes/pi").0, Agents::default());
        // agy and hev kit are agents; hev's other subcommands (the peers
        // runtime launching claude, the daemon) and other words are not.
        assert!(classify("agy --dangerously-skip-permissions").0.agy);
        assert!(classify("/Users/me/.local/bin/agy").0.agy);
        assert!(classify("hev kit").0.hev);
        assert!(classify("/Users/me/.local/bin/hev -w acme kit").0.hev);
        for command in [
            "/Users/me/.local/bin/hev peers runtime claude --plugin-dir /x",
            "hev dispatch supervise kit",
            "hev -w kit board",
            "vim kit/agy",
            "hevd harness",
        ] {
            assert_eq!(classify(command).0, Agents::default(), "{command}");
        }
        assert_eq!(
            classify("node /opt/@anthropic-ai/claude-code/cli.js").0,
            Agents {
                claude: true,
                ..Agents::default()
            }
        );
    }

    #[test]
    fn aggregates_sessions_and_uses_active_window_and_pane() {
        let sessions = parse_panes(
            &[
                "$2|project with spaces|2|100|0|1|20|boh|/wrong",
                "$2|project with spaces|2|100|1|1|21||/home/me/right|path",
                "$2|project with spaces|2|100|1|0|22||/wrong-again",
                "$1|alpha|0||1|1|10|foh|/alpha",
                "bad row",
            ]
            .join("\n")
            .replace('|', "\x1f"),
        );
        assert_eq!(sessions.len(), 2);
        assert_eq!(sessions[0].name, "alpha");
        assert_eq!(sessions[1].id, "$2");
        assert!(sessions[1].attached);
        assert_eq!(sessions[1].pane_pids, vec![20, 21, 22]);
        assert_eq!(sessions[1].path, "/home/me/right\x1fpath");
        assert!(sessions[0].foh);
        assert!(!sessions[1].foh);
    }

    #[test]
    fn handles_home_boundaries_and_age_thresholds() {
        assert_eq!(home_path("/home/me/project", "/home/me"), "~/project");
        assert_eq!(home_path("/home/me-too", "/home/me"), "/home/me-too");
        assert_eq!(home_path("/tmp", ""), "/tmp");
        for (seconds, expected) in [
            (0, "now"),
            (59, "now"),
            (60, "1m ago"),
            (3599, "59m ago"),
            (3600, "1h ago"),
            (86400, "1d ago"),
        ] {
            assert_eq!(time_ago(seconds), expected);
        }
    }
}
