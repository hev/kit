//! Native saved conversations and read-only remote status submenus.
use crate::process::Query;
use crate::{
    Config, Result,
    data::{Agents, BLUE, Description, GREEN, Item, RESET, display_text, home_path, time_ago},
    ui,
};
use std::{
    collections::HashMap,
    path::Path,
    process::{Command, Stdio},
};

fn read(config: &Config, mode: &str) -> Result<Vec<Vec<String>>> {
    if crate::native() {
        if mode != "history" {
            return Ok(Vec::new());
        }
        let output = crate::hev()
            .env("HEV_WORKSPACE", config.context())
            .arg("pick-history")
            .query()?;
        if !output.status.success() {
            return Err("could not read workspace history".into());
        }
        return Ok(output
            .stdout
            .split(|b| *b == b'\n')
            .filter_map(|row| serde_json::from_slice(row).ok())
            .collect());
    }
    // TMUX_PICKER_PYTHON skips a pyenv shim, which costs ~0.1s a call.
    let python = std::env::var("TMUX_PICKER_PYTHON")
        .ok()
        .filter(|p| !p.is_empty())
        .unwrap_or_else(|| "python3".into());
    let output = Command::new(python)
        .arg(config.scripts.join("tmux-picker-data.py"))
        .arg(mode)
        .env("TMUX_PICKER_CLIENT", config.client.as_deref().unwrap_or(""))
        .stdin(Stdio::null())
        .query()?;
    if !output.status.success() {
        return Err(format!(
            "Could not read {mode}: {}",
            String::from_utf8_lossy(&output.stderr)
        )
        .into());
    }
    Ok(String::from_utf8_lossy(&output.stdout)
        .lines()
        .map(|line| line.split('\t').map(str::to_owned).collect())
        .collect())
}

pub fn hosts(config: &Config, refresh: bool) -> Vec<Vec<String>> {
    if std::env::var("TMUX_STATUS_HOSTS")
        .unwrap_or_default()
        .trim()
        .is_empty()
    {
        return Vec::new();
    }
    scope_hosts(
        config,
        read(config, if refresh { "hosts-refresh" } else { "hosts" }).unwrap_or_else(|_| {
            vec![vec![
                "host".into(),
                "hosts".into(),
                "unknown".into(),
                "status helper unavailable".into(),
            ]]
        }),
    )
}

/// The glyph for a host's OS (`TMUX_STATUS_HOSTS`' third column): Font
/// Awesome's apple, linux and windows marks, else a plain server.
fn host_icon(kind: &str) -> &'static str {
    match kind {
        "apple" | "mac" | "macos" => "\u{f179}",
        "linux" => "\u{f17c}",
        "windows" => "\u{f17a}",
        _ => crate::frequents::HOST_ICON,
    }
}

/// A host row's parts: icon green while it answers, yellow when it doesn't,
/// and "N active" (agents mid-turn, headless runs and Expediters), or why it
/// is down.
fn host_status(r: &[String]) -> (String, String) {
    let field = |i: usize| r.get(i).map(String::as_str).unwrap_or_default();
    let online = field(2) == "online";
    let icon = format!(
        "\x1b[{}m{}\x1b[0m",
        if online { 32 } else { 33 },
        host_icon(field(5))
    );
    let status = match (online, field(4)) {
        (true, "") => "online".to_owned(),
        (true, active) => format!("{active} active"),
        (false, _) => "offline".to_owned(),
    };
    (icon, status)
}

/// Rows the helper saved last time (`name` in the state dir), read directly:
/// no Python on the way to the first draw.
fn saved(config: &Config, name: &str) -> Vec<Vec<String>> {
    std::fs::read_to_string(crate::config::state_dir(&config.home).join(name))
        .unwrap_or_default()
        .lines()
        .map(|line| line.split('\t').map(str::to_owned).collect())
        .collect()
}

/// The last saved server status at any age, without touching the network:
/// what the picker draws first, before fzf refreshes the footer.
pub fn hosts_cached(config: &Config) -> Vec<Vec<String>> {
    if std::env::var("TMUX_STATUS_HOSTS")
        .unwrap_or_default()
        .trim()
        .is_empty()
    {
        return Vec::new();
    }
    scope_hosts(config, saved(config, "hosts.tsv"))
}

pub fn scope_hosts(config: &Config, rows: Vec<Vec<String>>) -> Vec<Vec<String>> {
    rows.into_iter()
        .filter(|r| r.get(1).is_some_and(|host| config.allows_host(host)))
        .collect()
}

fn resume_command(config: &Config, agent: &str, sid: &str) -> Result<String> {
    let id = ui::shell_quote(sid);
    if crate::native() {
        return Ok(format!(
            "env HEV_WORKSPACE={} HEV_CONFIG={} {} pick-agent {} {id}",
            ui::shell_quote(config.context()),
            ui::shell_quote(&std::env::var("HEV_CONFIG")?),
            ui::shell_quote(&std::env::var("HEV_PICK_HEV")?),
            ui::shell_quote(agent)
        ));
    }
    Ok(match agent {
        "claude" => match &config.client {
            Some(client) => format!(
                "env HEV_WORKSPACE={} {} {} --resume {id}",
                ui::shell_quote(client),
                ui::shell_quote(&config.scripts.join("client-claude").to_string_lossy()),
                ui::shell_quote(client)
            ),
            None => format!("claude --resume {id}"),
        },
        "codex" => format!("codex resume {id}"),
        _ => return Err("Unsupported resume agent".into()),
    })
}

pub fn host_items(rows: &[Vec<String>]) -> Vec<Item> {
    rows.iter()
        .filter(|r| r.len() >= 4 && r[0] == "host")
        .map(|r| {
            let (icon, status) = host_status(r);
            Item::new(
                &format!("host:{}", r[1]),
                format!(
                    "  {icon}  {:<18} {} \x1b[2m· {}\x1b[0m",
                    display_text(&r[1]),
                    display_text(&status),
                    display_text(&r[3])
                ),
            )
        })
        .collect()
}

/// One line for the picker's footer: each autonomous host, its OS icon and
/// how many agents are active on it.
pub fn host_footer(rows: &[Vec<String>]) -> String {
    let hosts = rows
        .iter()
        .filter(|r| r.len() >= 4 && r[0] == "host")
        .map(|r| {
            let (icon, status) = host_status(r);
            format!(
                "{icon} {} \x1b[2m{}\x1b[0m",
                display_text(&r[1]),
                display_text(&status)
            )
        })
        .collect::<Vec<_>>()
        .join("    ");
    // Back of house: the hosts that do the work out of sight.
    if hosts.is_empty() {
        hosts
    } else {
        format!("\x1b[2mBOH\x1b[0m    {hosts}")
    }
}

/// What each live tmux session is about, keyed by session id: asked fresh
/// (the helper, ~100ms) or as last saved. A helper that fails costs only the
/// descriptions, never the picker.
pub fn describe(config: &Config, fresh: bool) -> HashMap<String, Description> {
    let rows = if fresh {
        read(config, "describe").unwrap_or_default()
    } else {
        saved(config, "describe.tsv")
    };
    rows.into_iter()
        .filter(|r| r.len() >= 5 && r[0] == "desc")
        .map(|r| {
            (
                r[1].clone(),
                Description {
                    title: r[3].clone(),
                    sentence: r[4].clone(),
                },
            )
        })
        .collect()
}

/// ctrl-s: straight into the one host, or pick which one first.
pub fn hosts_menu(rows: &[Vec<String>]) -> Result<()> {
    let items = host_items(rows);
    let key = match items.as_slice() {
        [] => return Ok(()),
        [only] => only.key.clone(),
        _ => match ui::choose(&items, "servers · enter details · esc back", false, &[])? {
            Some(choice) => choice.key,
            None => return Ok(()),
        },
    };
    match key.strip_prefix("host:") {
        Some(host) => host_menu(rows, host),
        None => Ok(()),
    }
}

fn detail(label: &str, value: &str) -> Item {
    Item::new("detail", format!("  {label:<12} {}", display_text(value)))
}

pub fn host_menu(rows: &[Vec<String>], host: &str) -> Result<()> {
    loop {
        let sessions: Vec<_> = rows
            .iter()
            .filter(|r| r.len() >= 9 && r[0] == "session" && r[1] == host)
            .collect();
        let mut items = vec![Item::new("back", "  ← back".into())];
        for (i, r) in sessions.iter().enumerate() {
            items.push(Item::new(
                &i.to_string(),
                format!(
                    "  {:<16} {:<9} {} · {} · {}",
                    display_text(&r[2]),
                    display_text(&r[3]),
                    display_text(&r[4]),
                    display_text(&r[5]),
                    display_text(&r[6])
                ),
            ));
        }
        if sessions.is_empty() {
            items.push(detail("Sessions", "None reported"));
        }
        let status = rows
            .iter()
            .find(|r| r.len() >= 4 && r[0] == "host" && r[1] == host)
            .map(|r| format!("{} · {}", r[2], r[3]))
            .unwrap_or_default();
        let Some(choice) = ui::choose(
            &items,
            &format!(
                "{host} · {status}\nRead-only snapshot · reception manages work · esc back (ctrl-r refreshes main menu)"
            ),
            false,
            &[],
        )?
        else {
            return Ok(());
        };
        if choice.key == "back" {
            return Ok(());
        }
        let Some(r) = choice
            .key
            .parse::<usize>()
            .ok()
            .and_then(|i| sessions.get(i))
        else {
            continue;
        };
        let details = vec![
            Item::new("back", "  ← back to sessions".into()),
            detail("Session", &r[2]),
            detail("Status", &r[3]),
            detail("Project", &r[4]),
            detail("Agent", &r[5]),
            detail("Task", &r[6]),
            detail("Updated", &r[7]),
            detail("Last result", &r[8]),
        ];
        while let Some(choice) = ui::choose_wrapped(
            &details,
            "Session details · read only · esc back",
            false,
            &[],
        )? {
            if choice.key == "back" {
                break;
            }
        }
    }
}

/// A saved conversation drawn like a running session: project, live dot, age,
/// agent and folder, then its title and the last prompt typed on a second line.
fn resume_row(r: &[String], home: &str, now: u64) -> String {
    let field = |i: usize| r.get(i).map(String::as_str).unwrap_or_default();
    let status = if field(7).is_empty() {
        "○".to_owned()
    } else {
        format!("{GREEN}●{RESET}")
    };
    let age = field(8)
        .parse::<u64>()
        .map(|at| time_ago(now.saturating_sub(at)))
        .unwrap_or_else(|_| field(4).to_owned());
    let agents = Agents {
        claude: field(0) == "claude",
        codex: field(0) == "codex",
        pi: field(0) == "pi",
        agy: field(0) == "agy",
        hev: field(0) == "hev",
    };
    let project = Path::new(field(2))
        .file_name()
        .and_then(|name| name.to_str())
        .unwrap_or(field(2));
    let mut row = format!(
        "  ⬡  {:<18} {status} {age:<7}  {}{BLUE}{}{RESET}",
        display_text(project),
        agents.badge(),
        display_text(&home_path(field(2), home))
    );
    // Older helpers send no bare title or sentence: fall back to the title.
    let description = if r.len() >= 11 {
        Description {
            title: field(9).into(),
            sentence: field(10).into(),
        }
    } else {
        Description {
            title: field(3).into(),
            sentence: String::new(),
        }
    };
    if let Some(line) = description.line() {
        row.push_str(&format!("\n        {line}"));
    }
    row
}

pub fn resume(config: &Config) -> Result<bool> {
    loop {
        // Re-read each time, including after returning from details: a session may
        // have started elsewhere while the submenu was open.
        let rows = read(config, "history")?;
        let sessions: Vec<_> = rows.iter().filter(|r| r.len() >= 8).collect();
        let mut items = vec![Item::new("back", "  ← back".into())];
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        for (i, r) in sessions.iter().enumerate() {
            items.push(Item::new(&i.to_string(), resume_row(r, &config.home, now)));
        }
        if sessions.is_empty() {
            items.push(detail("History", "No local saved conversations found"));
        }
        let Some(choice) = ui::choose(
            &items,
            "Resume conversation · type to search · enter details · esc back",
            false,
            &[],
        )?
        else {
            return Ok(false);
        };
        if choice.key == "back" {
            return Ok(false);
        }
        let Some(row) = choice
            .key
            .parse::<usize>()
            .ok()
            .and_then(|i| sessions.get(i))
        else {
            continue;
        };
        let available = Path::new(&row[2]).is_dir();
        let action = if row[7].starts_with('$') {
            "Attach to running conversation"
        } else if !row[7].is_empty() {
            "Already loaded; no unique tmux pane identified"
        } else if !available {
            "Original directory no longer exists"
        } else {
            "Resume this conversation"
        };
        let can_open = row[7].starts_with('$') || (row[7].is_empty() && available);
        let details = vec![
            Item::new(
                if can_open { "resume" } else { "detail" },
                format!("  → {action}"),
            ),
            Item::new("back", "  ← back to history".into()),
            detail("Title", &row[3]),
            detail("Agent", &row[0]),
            detail("Last active", &row[4]),
            detail("Directory", &row[2]),
            detail("Branch", &row[5]),
            detail("Session ID", &row[1]),
            detail("First prompt", &row[6]),
        ];
        while let Some(choice) = ui::choose_wrapped(
            &details,
            "Conversation details · enter resume · esc back",
            false,
            &[],
        )? {
            if choice.key == "back" {
                break;
            }
            if choice.key != "resume" {
                continue;
            }
            // Recheck exact identity just before launch to avoid duplicating a live thread.
            let current = read(config, "history")?;
            let current = current
                .iter()
                .find(|r| r.len() >= 8 && r[0] == row[0] && r[1] == row[1])
                .ok_or("Conversation is no longer available")?;
            if current[7].starts_with('$') {
                crate::connect(config, &current[7])?;
                return Ok(true);
            }
            if !current[7].is_empty() {
                break;
            }
            let command = resume_command(config, &current[0], &current[1])?;
            let project = Path::new(&current[2])
                .file_name()
                .and_then(|s| s.to_str())
                .unwrap_or("resume");
            let project: String = project
                .chars()
                .map(|c| {
                    if c.is_alphanumeric() || c == '-' || c == '_' {
                        c
                    } else {
                        '-'
                    }
                })
                .collect();
            let mut error = None;
            let name = crate::frequents::next_session_name(&project, |name| {
                crate::has_session(&format!("={name}")).unwrap_or_else(|e| {
                    error = Some(e);
                    false
                })
            });
            if let Some(error) = error {
                return Err(error);
            }
            crate::open_agent(config, &name, &current[2], &command)?;
            return Ok(true);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn both_contexts_scope_footer_and_server_items() {
        let mut config = Config::load();
        config.workspace_hosts = HashMap::from([("bcc".into(), vec!["win-oven".into()])]);
        let rows: Vec<Vec<String>> = ["mini", "oven", "tower", "win-oven"]
            .iter()
            .flat_map(|h| {
                vec![
                    vec![
                        "host".into(),
                        h.to_string(),
                        "online".into(),
                        "running".into(),
                    ],
                    vec![
                        "session".into(),
                        h.to_string(),
                        "d-private".into(),
                        "running".into(),
                    ],
                ]
            })
            .collect();
        for client in [None, Some("bcc".to_owned())] {
            config.client = client;
            let scoped = scope_hosts(&config, rows.clone());
            let footer = host_footer(&scoped);
            let items = host_items(&scoped);
            for host in ["mini", "oven", "tower", "win-oven"] {
                let allowed = if config.client.is_some() {
                    host == "win-oven"
                } else {
                    host != "win-oven"
                };
                assert_eq!(footer.contains(&format!(" {host} ")), allowed);
                assert_eq!(
                    items.iter().any(|i| i.key == format!("host:{host}")),
                    allowed
                );
                assert_eq!(
                    scoped.iter().any(|r| r[0] == "session" && r[1] == host),
                    allowed
                );
            }
        }
    }

    #[test]
    fn claude_resume_uses_the_context_login() {
        let mut config = Config::load();
        config.client = Some("bcc".into());
        let command = resume_command(&config, "claude", "id").unwrap();
        assert!(command.contains("HEV_WORKSPACE='bcc'"));
        assert!(command.contains("client-claude' 'bcc' --resume 'id'"));
        config.client = None;
        assert_eq!(
            resume_command(&config, "claude", "id").unwrap(),
            "claude --resume 'id'"
        );
    }
}
