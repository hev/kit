mod config;
mod data;
mod frequents;
mod history;
mod process;
mod procs;
mod ui;
mod wall;

use crate::process::Query;
use config::Config;
use data::{GREEN, Item, RESET, Snapshot, display_text};
use std::{
    env,
    io::{self, IsTerminal, Write},
    os::unix::process::CommandExt,
    path::Path,
    process::{Command, Stdio},
    thread,
    time::Duration,
};
use ui::Choice;

type Result<T> = std::result::Result<T, Box<dyn std::error::Error + Send + Sync>>;

fn hev() -> Command {
    Command::new(env::var_os("HEV_PICK_HEV").unwrap_or_else(|| "hev".into()))
}

fn native() -> bool {
    env::var_os("HEV_PICK_HEV").is_some() && env::var_os("TMUX_PICKER_SCRIPT_DIR").is_none()
}

fn close_sessions(config: &Config, ids: &[&str]) -> Result<()> {
    if native() {
        run(hev()
            .env("HEV_WORKSPACE", config.context())
            .arg("close")
            .args(ids))
    } else {
        run(Command::new(config.scripts.join("tmux-picker-close.py")).args(ids))
    }
}

fn run(command: &mut Command) -> Result<()> {
    let status = command.query()?.status;
    if !status.success() {
        return Err(format!("command exited with {status}").into());
    }
    Ok(())
}

fn connect(config: &Config, target: &str) -> Result<()> {
    let mut command = Command::new("tmux");
    if config.in_tmux {
        run(command.args(["switch-client", "-t", target]))
    } else {
        Err(command.args(["attach", "-t", target]).exec().into())
    }
}

fn has_session(target: &str) -> Result<bool> {
    Ok(Command::new("tmux")
        .args(["has-session", "-t", target])
        .stderr(Stdio::null())
        .query()?
        .status
        .success())
}

// A fresh session in a project folder with `command` (an agent, usually the
// one ctrl-a last chose, else `TMUX_AGENT`) typed into its shell rather than run as the session
// command, so ending the conversation leaves the folder open. A session
// already using the name is joined as it is.
fn open_agent(config: &Config, name: &str, directory: &str, command: &str) -> Result<()> {
    let target = format!("={name}");
    if has_session(&target)? {
        return connect(config, &target);
    }
    // send-keys resolves its target as a pane, where the `=name` exact-session
    // form is refused ("can't find pane"), so address the new session by the
    // id new-session prints: exact, and the same handle recent sessions use.
    let output = Command::new("tmux")
        .args([
            "new-session",
            "-d",
            "-s",
            name,
            "-c",
            directory,
            "-P",
            "-F",
            "#{session_id}",
        ])
        .stderr(Stdio::inherit())
        .query()?;
    if !output.status.success() {
        return Err(format!("tmux new-session exited with {}", output.status).into());
    }
    let id = String::from_utf8_lossy(&output.stdout).trim().to_owned();
    if !id.starts_with('$') {
        return Err(format!("tmux new-session printed no session id: {id:?}").into());
    }
    // No command: just a shell in the folder.
    if !command.is_empty() {
        run(Command::new("tmux").args(["send-keys", "-t", &id, command, "Enter"]))?;
    }
    connect(config, &id)
}

// The personal launcher starts a FOH session, `session`, in the harness
// ctrl-a chose, for a table if given (none from "new session": the FOH
// routes the work itself), and switches to it itself. Open ones are resumed
// from the session list.
// With a client, `table` is the client's name and FOH_CLIENT gives claude
// the client's own login.
fn open_foh(
    config: &Config,
    launcher: &str,
    table: Option<&str>,
    client: Option<&str>,
    directory: &str,
    session: &str,
) -> Result<()> {
    if launcher == "@kit" {
        let workspace = client.unwrap_or("hev");
        let agent = config.agent_for_client(client);
        let mut tmux = Command::new("tmux");
        // Multiple command arguments bypass shell parsing. Use the exact new
        // session ID for subsequent tagging and selection.
        let output = tmux
            .args([
                "new-session",
                "-d",
                "-P",
                "-F",
                "#{session_id}",
                "-s",
                session,
                "-c",
                directory,
                "-e",
                &format!("HEV_WORKSPACE={workspace}"),
                "-e",
                &format!("HEV_CONFIG={}", env::var("HEV_CONFIG")?),
            ])
            .arg(env::var_os("HEV_PICK_HEV").ok_or("launch reception with hev pick")?)
            .args(["pick-agent", agent])
            .query()?;
        let id = String::from_utf8_lossy(&output.stdout);
        let id = id.trim();
        if !output.status.success() || !id.starts_with('$') {
            return Err("could not start reception".into());
        }
        run(Command::new("tmux").args([
            "set-option",
            "-t",
            id,
            "@peers-role",
            "foh",
            ";",
            "set-option",
            "-t",
            id,
            "@hev-workspace",
            workspace,
            ";",
            "set-option",
            "-t",
            id,
            "@hev-harness",
            agent,
        ]))?;
        return connect(config, id);
    }
    let mut command = Command::new(launcher);
    command
        .args([
            "--agent",
            config.agent_for_client(client),
            "--session",
            session,
        ])
        .current_dir(directory);
    match table {
        Some(table) => command.env("FOH_TABLE", table),
        None => command.env_remove("FOH_TABLE"),
    };
    match client {
        Some(client) => command.env("FOH_CLIENT", client),
        None => command.env_remove("FOH_CLIENT"),
    };
    let status = command.query()?.status;
    if !status.success() {
        return Err(format!("launcher exited with {status}").into());
    }
    Ok(())
}

// A new FOH session: the client's (foh-NAME in its folder, claude under its
// own login) or, with none, yours (foh-hev in TMUX_FOH_DIR). Enter takes the
// next free number; ctrl-n asks for a name. false when nothing was started.
fn open_client_or_hev(
    config: &Config,
    client: Option<&frequents::Frequent>,
    pressed: Option<&str>,
) -> Result<bool> {
    let Some(launcher) = frequents::launcher() else {
        return Ok(false);
    };
    let (base, directory) = match client {
        Some(client) => (format!("foh-{}", client.name), client.path.clone()),
        None => (frequents::FOH_BASE.to_owned(), config.foh_dir.clone()),
    };
    if !Path::new(&directory).is_dir() {
        ui::style(&format!("Directory not found: {directory}"), "#f38ba8")?;
        thread::sleep(Duration::from_secs(2));
        return Ok(false);
    }
    let session = if pressed == Some("ctrl-n") {
        let Some(session) = ui::input("Session name: ", "", 40, &format!("{base}-"))? else {
            return Ok(false);
        };
        session
    } else {
        next_free(&base)?
    };
    let name = client.map(|c| c.name.as_str());
    open_foh(config, &launcher, name, name, &directory, &session)?;
    Ok(true)
}

// The mini also opens reception directly, using the shell-owned launcher.
fn open_table(config: &Config, table: &frequents::Table) -> Result<()> {
    let launcher = config.scripts.join("reception-agent");
    let session = next_free(&table.session())?;
    open_foh(
        config,
        &launcher.to_string_lossy(),
        Some(&table.theme),
        None,
        &table.path,
        &session,
    )
}

// The plain name while it is free, then `-2`, `-3`, ….
fn next_free(name: &str) -> Result<String> {
    let mut failure = None;
    let session = frequents::next_session_name(name, |candidate| {
        has_session(&format!("={candidate}")).unwrap_or_else(|error| {
            failure = Some(error);
            false
        })
    });
    match failure {
        Some(error) => Err(error),
        None => Ok(session),
    }
}

fn kill_session(key: &str) -> Result<()> {
    // fzf passes the hidden stable ID, never a name parsed out of the display.
    if !key.starts_with('$') {
        return Ok(());
    }
    let snapshot = Snapshot::collect()?;
    let Some(session) = snapshot.sessions.iter().find(|session| session.id == key) else {
        return Ok(());
    };
    if native() || session.foh {
        return close_sessions(&Config::load(), &[&session.id]);
    }
    // A session can disappear between the snapshot and this command.
    Command::new("tmux")
        .args(["kill-session", "-t", &session.id])
        .stderr(Stdio::null())
        .query()?
        .status;
    Ok(())
}

// Clear tmux: every session in the current context (the client's, or
// yours), never the other contexts'. The one this picker runs in goes last,
// since killing it ends the picker. true when the picker should exit.
fn clear_context(config: &Config) -> Result<bool> {
    let snapshot = Snapshot::collect()?;
    let shown = snapshot.in_context(config);
    if shown.is_empty() {
        return Ok(false);
    }
    let current = if config.in_tmux {
        let output = Command::new("tmux")
            .args(["display-message", "-p", "#{session_id}"])
            .stderr(Stdio::null())
            .query()?;
        String::from_utf8_lossy(&output.stdout).trim().to_owned()
    } else {
        String::new()
    };
    let here = shown.iter().any(|s| s.id == current);
    println!();
    let foh = shown.iter().filter(|s| s.foh).count();
    let prompt = format!(
        "Close all {} {} tmux session(s){}",
        shown.len(),
        config.context(),
        if foh > 0 {
            format!(", telling the Expediter about {foh} FOH")
        } else {
            String::new()
        }
    );
    if !ui::confirm(
        &format!(
            "{prompt}{}?",
            if here { " (including this one)" } else { "" }
        ),
        "Kill all",
    )? {
        return Ok(false);
    }
    // The helper notifies the Expediter for each FOH before closing it and
    // kills the rest as they are. This picker's own session goes last.
    let mut ids: Vec<&str> = shown.iter().map(|s| s.id.as_str()).collect();
    ids.sort_by_key(|id| *id == current);
    close_sessions(config, &ids)?;
    Ok(true)
}

fn remote_command(config: &Config, name: Option<&str>) -> Command {
    let destination = config.ssh_destination();
    let host = destination
        .split_once('@')
        .map_or(destination.as_str(), |(_, host)| host);
    let args = [
        "-t",
        "-o",
        "StrictHostKeyChecking=accept-new",
        "--",
        &destination,
    ];
    let mut command = if config.in_tmux {
        let mut command = Command::new("tmux");
        let window = name.map_or_else(|| host.to_owned(), |name| format!("{name}@{host}"));
        // Multiple tmux command arguments execute directly, avoiding a local shell.
        command.args([
            "new-window",
            "-n",
            &window,
            "env",
            "TERM=xterm-256color",
            "ssh",
        ]);
        command
    } else {
        let mut command = Command::new("ssh");
        command.env("TERM", "xterm-256color");
        command
    };
    command.args(args);
    if let Some(name) = name {
        // SSH passes its command through a remote shell; quote at that boundary.
        command.arg(format!("tmux new-session -A -s {}", ui::shell_quote(name)));
    }
    command
}

// The remote machine's landing screen: a plain interactive login, which on the
// mini is the picker itself.
fn open_floor(config: &Config) -> Result<()> {
    let mut command = remote_command(config, None);
    if config.in_tmux {
        run(&mut command)
    } else {
        Err(command.exec().into())
    }
}

// Bypass the remote login menu and let the desk attach to its own tmux socket.
fn open_foreman(config: &Config) -> Result<()> {
    let mut command = remote_command(config, None);
    command.arg(&config.foreman_command);
    if config.in_tmux {
        run(&mut command)
    } else {
        Err(command.exec().into())
    }
}

// true means a remote connection was opened; false returns to the local picker.
fn remote_picker(config: &Config) -> Result<bool> {
    ui::clear()?;
    ui::style(
        &format!("Fetching sessions from {}...", display_text(&config.remote)),
        "#a6e3a1",
    )?;
    let output = Command::new("ssh").args([
        "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new", "--", &config.ssh_destination(),
        "tmux list-sessions -F '#{session_name}|#{session_windows}|#{session_attached}' 2>/dev/null",
    ]).stdin(Stdio::null()).stderr(Stdio::inherit()).query()?;
    let mut names = Vec::new();
    let mut items = vec![Item::new(
        "floor",
        "  ⬢  the floor            what the factories are doing".into(),
    )];
    for line in String::from_utf8_lossy(&output.stdout).lines() {
        // Parse from the right so a session name may contain pipes or spaces.
        let fields: Vec<_> = line.rsplitn(3, '|').collect();
        if fields.len() != 3 || fields[2].is_empty() {
            continue;
        }
        let icon = if fields[0].parse::<u32>().unwrap_or(0) > 0 {
            format!("{GREEN}●{RESET}")
        } else {
            "○".into()
        };
        items.push(Item::new(
            &format!("remote-{}", names.len()),
            format!(
                "  ⬡  {:<18} {icon} {}w",
                display_text(fields[2]),
                display_text(fields[1])
            ),
        ));
        names.push(fields[2].to_owned());
    }
    items.push(Item::new("new", "  +  new remote session...".into()));
    let header = format!("{} · enter open · esc back", display_text(&config.remote));
    let Some(Choice { key, .. }) = ui::choose(&items, &header, false, &[])? else {
        return Ok(false);
    };
    let name = if key == "floor" {
        // A plain interactive login preserves the remote machine's landing screen.
        None
    } else if key == "new" {
        let Some(name) = ui::input("Session name: ", "session-name", 40, "")? else {
            return Ok(false);
        };
        Some(name)
    } else {
        let index: usize = key
            .strip_prefix("remote-")
            .ok_or("invalid remote selection")?
            .parse()?;
        Some(names.get(index).ok_or("invalid remote session")?.clone())
    };
    let mut command = remote_command(config, name.as_deref());
    if config.in_tmux {
        run(&mut command)?;
    } else {
        return Err(command.exec().into());
    }
    Ok(true)
}

fn local_picker(config: &mut Config) -> Result<()> {
    ui::require_dependencies()?;
    let servers = !env::var("TMUX_STATUS_HOSTS")
        .unwrap_or_default()
        .trim()
        .is_empty();
    loop {
        ui::clear()?;
        let items = Snapshot::collect()?.items(config, false);
        // Never wait on the network here: the saved check draws now and fzf
        // fetches a fresh one in the background (--emit-footer).
        let mut hosts = history::hosts_cached(config);
        let footer = match history::host_footer(&hosts) {
            footer if footer.is_empty() && servers => "\x1b[2mchecking servers…\x1b[0m".to_owned(),
            footer => footer,
        };
        let remote_keys = if config.remote.is_empty() || servers {
            ""
        } else if config.foreman_command.is_empty() {
            "ctrl-f floor · "
        } else {
            "ctrl-f floor · ctrl-g foreman · "
        };
        // The agent is in the header because it decides what every row
        // launches, and it is the setting most likely to be wrong (a plan out
        // of credits) at the moment the picker opens.
        let client_key = if config.clients.is_empty() {
            String::new()
        } else {
            format!("ctrl-o workspace: {} · ", config.context())
        };
        let header = format!(
            "enter open · ctrl-n named · ctrl-a harness: {} · {client_key}{remote_keys}{}ctrl-w wall · delete/ctrl-x kill{} · ctrl-r refresh · esc quit",
            config.effective_agent(),
            if footer.is_empty() {
                ""
            } else {
                "ctrl-s servers · "
            },
            if config.hide_kill_all {
                ""
            } else {
                " · ctrl-l clear"
            }
        );
        let mut expect = vec![
            "ctrl-n", "ctrl-f", "ctrl-g", "ctrl-a", "ctrl-w", "ctrl-r", "ctrl-s", "ctrl-l",
        ];
        if !config.clients.is_empty() {
            expect.insert(1, "ctrl-o");
        }
        let Some(Choice { key, pressed }) = ui::choose_with_footer(
            &items,
            &header,
            &footer,
            true,
            &expect,
            config.context_color(),
        )?
        else {
            return Ok(());
        };
        if pressed.as_deref() == Some("ctrl-r") {
            history::hosts(config, true);
            continue;
        }
        // Cycling redraws the picker with the new agent in the header, so the
        // choice is confirmed before anything is launched with it.
        if pressed.as_deref() == Some("ctrl-a") {
            let next = config::next_agent(config.active_agents(), config.effective_agent());
            config.set_agent(next);
            continue;
        }
        // Same for the client: the header shows the new one before anything
        // starts in it.
        if pressed.as_deref() == Some("ctrl-o") {
            let next = config::next_client(&config.clients, config.client.as_deref());
            config.set_client(next);
            continue;
        }
        // The floor is one keystroke from anywhere in the list, because the
        // remote section is at the bottom and "what are the factories doing"
        // is the question that opens this picker most often.
        if pressed.as_deref() == Some("ctrl-f") || (pressed.is_none() && key == "floor") {
            if config.remote.is_empty() {
                continue;
            }
            return open_floor(config);
        }
        if pressed.as_deref() == Some("ctrl-g") || (pressed.is_none() && key == "foreman") {
            if config.remote.is_empty() || config.foreman_command.is_empty() {
                continue;
            }
            return open_foreman(config);
        }
        if pressed.as_deref() == Some("ctrl-s") {
            // The background refresh may have landed since the list drew.
            hosts = history::hosts_cached(config);
            history::hosts_menu(&hosts)?;
            continue;
        }
        // Every agent in this context at once, from the wall row or with
        // ctrl-w from whichever row the cursor is on.
        if pressed.as_deref() == Some("ctrl-w") || (pressed.is_none() && key == "wall") {
            return wall::run(config, None);
        }
        // ctrl-l acts like the clear tmux row, from wherever the cursor is.
        let key = if pressed.as_deref() == Some("ctrl-l") {
            if config.hide_kill_all {
                continue;
            }
            "kill-tmux".to_string()
        } else {
            key
        };
        match key.as_str() {
            "resume" => {
                if history::resume(config)? {
                    return Ok(());
                }
            }
            key if key.starts_with("host:") => {
                history::host_menu(&hosts, &key[5..])?;
            }
            "foh-new" => {
                let client = config.current_client().cloned();
                if open_client_or_hev(config, client.as_ref(), pressed.as_deref())? {
                    return Ok(());
                }
            }
            // A client row: a new FOH session for that client, whatever the
            // current context.
            key if key.starts_with("client:") => {
                let name = &key["client:".len()..];
                let Some(client) = config.clients.iter().find(|c| c.name == name).cloned() else {
                    return Err(format!("no workspace named {name} is configured").into());
                };
                if open_client_or_hev(config, Some(&client), pressed.as_deref())? {
                    return Ok(());
                }
            }
            // New client: a name, a folder under the clients folder with the
            // setup brief (config/new-client.md) as its AGENTS.md, and a FOH
            // session there under the main login to do the setup.
            "new-client" => {
                let Some(launcher) = frequents::launcher() else {
                    continue;
                };
                let Some(name) = ui::input("New workspace (short name, e.g. acme): ", "", 30, "")?
                else {
                    continue;
                };
                let name = name.trim().to_lowercase();
                let taken = config
                    .clients
                    .iter()
                    .chain(&config.archive)
                    .any(|c| c.name == name)
                    || config.tables.iter().any(|t| t.theme == name)
                    || name == "hev";
                let valid = !name.is_empty()
                    && name.chars().all(|c| c.is_ascii_alphanumeric() || c == '-')
                    && !name.starts_with('-');
                if !valid || taken {
                    let why = if taken {
                        "is already taken"
                    } else {
                        "isn't a valid name (letters, digits, -)"
                    };
                    ui::style(&format!("{name:?} {why}"), "#f38ba8")?;
                    thread::sleep(Duration::from_secs(2));
                    continue;
                }
                if launcher == "@kit" {
                    let directory = format!("{}/workspace/{name}", config.home);
                    std::fs::create_dir_all(&directory)?;
                    run(hev().args(["workspace", "add", &name, "--dir", &directory]))?;
                    let session = next_free(&format!("foh-{name}"))?;
                    return open_foh(
                        config,
                        &launcher,
                        Some(&name),
                        Some(&name),
                        &directory,
                        &session,
                    );
                }
                let directory = format!("{}/workspace/clients/{name}", config.home);
                let guide = Path::new(&directory).join("AGENTS.md");
                if !guide.exists() {
                    std::fs::create_dir_all(&directory)?;
                    let brief =
                        std::fs::read_to_string(config.scripts.join("../config/new-client.md"))?;
                    std::fs::write(&guide, brief.replace("{{NAME}}", &name))?;
                    let link = Path::new(&directory).join("CLAUDE.md");
                    if !link.exists() {
                        std::os::unix::fs::symlink("AGENTS.md", link)?;
                    }
                }
                let session = next_free(&format!("foh-{name}"))?;
                return open_foh(config, &launcher, None, None, &directory, &session);
            }
            // The archive row: past clients. Picking one starts foh-NAME in
            // its folder under the main login, with no context switch.
            "archive" => {
                let Some(launcher) = frequents::launcher() else {
                    continue;
                };
                let items: Vec<Item> = config
                    .archive
                    .iter()
                    .map(|c| {
                        Item::new(
                            &c.name,
                            format!(
                                "  ▤  {:<16} {}{}{RESET}",
                                c.name,
                                data::BLUE,
                                c.path.replacen(&config.home, "~", 1)
                            ),
                        )
                    })
                    .collect();
                let Some(choice) = ui::choose(
                    &items,
                    "archive · past workspaces · enter open · esc back",
                    false,
                    &[],
                )?
                else {
                    continue;
                };
                let Some(past) = config
                    .archive
                    .iter()
                    .find(|c| c.name == choice.key)
                    .cloned()
                else {
                    continue;
                };
                if !Path::new(&past.path).is_dir() {
                    ui::style(&format!("Directory not found: {}", past.path), "#f38ba8")?;
                    thread::sleep(Duration::from_secs(2));
                    continue;
                }
                if launcher == "@kit" {
                    return Err("restore this archived workspace before starting reception".into());
                }
                let session = next_free(&format!("foh-{}", past.name))?;
                return open_foh(config, &launcher, None, None, &past.path, &session);
            }
            "remote" => {
                if remote_picker(config)? {
                    return Ok(());
                }
            }
            "kill-ai" => {
                run(&mut Command::new(config.scripts.join("ai-kill.sh")))?;
            }
            "kill-tmux" => {
                if clear_context(config)? {
                    return Ok(());
                }
            }
            "checkin" => {
                return open_agent(
                    config,
                    data::CHECKIN,
                    &config.checkin_dir,
                    &config.checkin_command,
                );
            }
            "separator" => {}
            // A project row (TMUX_FOH_PLACES): front of house for that theme,
            // foh-THEME[-N] in its home. ctrl-n names it.
            key if key.starts_with("place:") => {
                let Some(launcher) = frequents::launcher() else {
                    continue;
                };
                let name = &key["place:".len()..];
                let Some(place) = config.places.iter().find(|p| p.name == name).cloned() else {
                    return Err(format!("no FOH project named {name} is configured").into());
                };
                if !Path::new(&place.path).is_dir() {
                    ui::style(&format!("Directory not found: {}", place.path), "#f38ba8")?;
                    thread::sleep(Duration::from_secs(2));
                    continue;
                }
                let base = format!("foh-{name}");
                let session = if pressed.as_deref() == Some("ctrl-n") {
                    let Some(session) = ui::input("Session name: ", "", 40, &format!("{base}-"))?
                    else {
                        continue;
                    };
                    session
                } else {
                    next_free(&base)?
                };
                return open_foh(config, &launcher, Some(name), None, &place.path, &session);
            }
            key if key.starts_with("freq:") => {
                let name = &key["freq:".len()..];
                let Some(frequent) = config.frequents.iter().find(|f| f.name == name) else {
                    return Err(format!("no frequent project named {name} is configured").into());
                };
                if !Path::new(&frequent.path).is_dir() {
                    ui::style(
                        &format!("Directory not found: {}", frequent.path),
                        "#f38ba8",
                    )?;
                    thread::sleep(Duration::from_secs(2));
                    continue;
                }
                // A project row is always a plain session (the cluster stays
                // out of it); only "new session" is front of house. Without a
                // FOH launcher (the mini) a project with a table opens it.
                let table = frequents::table_for(frequent, &config.tables);
                if pressed.is_none()
                    && frequents::launcher().is_none()
                    && let Some(table) = table
                {
                    return open_table(config, table);
                }
                // Enter takes the next free number; ctrl-n asks for a name,
                // offered with the project prefix already typed.
                let session = if pressed.as_deref() == Some("ctrl-n") {
                    let Some(session) = ui::input("Session name: ", "", 40, &format!("{name}-"))?
                    else {
                        continue;
                    };
                    session
                } else {
                    next_free(name)?
                };
                // The shell row is a directory drop: a shell, no agent.
                let command = if frequent.path == config.shell_dir {
                    String::new()
                } else {
                    config.project_command()
                };
                return open_agent(config, &session, &frequent.path, &command);
            }
            id if id.starts_with('$') => return connect(config, id),
            _ => return Err("unknown selection".into()),
        }
    }
}

fn main() {
    if let Err(error) = main_result() {
        if error
            .downcast_ref::<io::Error>()
            .is_some_and(|e| e.kind() == io::ErrorKind::BrokenPipe)
        {
            return;
        }
        eprintln!("hev-pick: {error}");
        // A popup exits immediately on failure; fzf's execute+reload also erases
        // stderr. Keep interactive failures visible until the operator dismisses.
        if env::args().nth(1).as_deref() == Some("--kill-session")
            && io::stdin().is_terminal()
            && io::stderr().is_terminal()
        {
            eprintln!("No further close actions will run. Press Enter to return.");
            let mut line = String::new();
            let _ = io::stdin().read_line(&mut line);
        }
        std::process::exit(1);
    }
}

fn main_result() -> Result<()> {
    let args: Vec<_> = env::args().skip(1).collect();
    match args.first().map(String::as_str) {
        Some("--help" | "-h") => {
            println!(
                "hev-pick {}

Usage: hev pick [--emit-list | --wall [COLSxROWS]]
       hev wall [COLSxROWS]

Select a workspace session with Enter. Ctrl-o switches workspaces, Ctrl-a switches
harnesses, Ctrl-n names a session and Ctrl-w opens the agent wall.
The wall shows all workspaces and running dispatch logs. Tab moves focus,
z zooms, Enter jumps to a pane or zooms a dispatch tile and q quits.",
                env!("CARGO_PKG_VERSION")
            );
            Ok(())
        }
        Some("--version") => {
            println!("hev-pick {}", env!("CARGO_PKG_VERSION"));
            Ok(())
        }
        Some("--emit-list" | "--emit-items") => {
            let config = Config::load();
            let items = Snapshot::collect()?.items(&config, true);
            let mut out = data::render(&items, args[0] == "--emit-items");
            // The list for humans also shows the footer; fzf's reload must not.
            if args[0] == "--emit-list" {
                let footer = history::host_footer(&history::hosts(&config, false));
                if !footer.is_empty() {
                    out.push_str(&format!("\n  {footer}\n"));
                }
            }
            io::stdout().lock().write_all(out.as_bytes())?;
            Ok(())
        }
        Some("--emit-reload") => {
            // fzf's start binding: the fresh list (with new session
            // descriptions) in a file, and the action that swaps it in.
            let config = Config::load();
            let items = Snapshot::collect()?.items(&config, true);
            let path =
                config::state_dir(&config.home).join(format!("reload.{}", std::process::id()));
            std::fs::create_dir_all(path.parent().unwrap_or(Path::new(".")))?;
            use std::os::unix::fs::OpenOptionsExt;
            // A cancelled fzf transform may never consume its file.
            for entry in std::fs::read_dir(path.parent().unwrap())?.flatten() {
                if entry
                    .file_name()
                    .to_string_lossy()
                    .strip_prefix("reload.")
                    .is_some_and(|id| id.parse::<u32>().is_ok())
                    && entry
                        .metadata()
                        .and_then(|m| m.modified())
                        .ok()
                        .and_then(|t| t.elapsed().ok())
                        .is_some_and(|age| age > Duration::from_secs(3600))
                {
                    let _ = std::fs::remove_file(entry.path());
                }
            }
            std::fs::OpenOptions::new()
                .create_new(true)
                .write(true)
                .mode(0o600)
                .open(&path)?
                .write_all(data::render(&items, true).as_bytes())?;
            let file = ui::shell_quote(&path.to_string_lossy());
            println!("reload-sync(cat {file}; rm -f {file})");
            Ok(())
        }
        Some("--emit-footer") => {
            // fzf's start binding: the live server status (reusing a check
            // under 20s old), as the footer's new text.
            let config = Config::load();
            println!("{}", history::host_footer(&history::hosts(&config, false)));
            Ok(())
        }
        Some("--kill-session") => {
            kill_session(args.get(1).ok_or("--kill-session requires a session ID")?)
        }
        Some("--wall") => {
            let grid = match args.get(1) {
                Some(value) => Some(
                    wall::parse_grid(value).ok_or("--wall takes COLSxROWS from 1x1 to 16x16")?,
                ),
                None => None,
            };
            wall::run(&Config::load(), grid)
        }
        None => local_picker(&mut Config::load()),
        Some(_) => Err("unknown option, see hev pick --help".into()),
    }
}
