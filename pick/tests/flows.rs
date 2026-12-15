//! Exercise actions with fake commands. No test touches a real tmux server or SSH host.
use std::{
    fs,
    os::unix::fs::PermissionsExt,
    path::PathBuf,
    process::{Command, Output},
    sync::atomic::{AtomicU64, Ordering},
};

static NEXT: AtomicU64 = AtomicU64::new(0);

struct Fixture {
    root: PathBuf,
}

impl Fixture {
    fn new() -> Self {
        let root = std::env::temp_dir().join(format!(
            "tmux-picker-test-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        fs::create_dir_all(root.join("bin")).unwrap();
        let fixture = Self { root };
        fixture.write("config.toml", "[workspaces.bcc]\nhosts=['win-oven']\n");
        fixture.write(
            "panes",
            "$7\x1fproject with spaces\x1f2\x1f100\x1f1\x1f1\x1f10\x1f\x1f/home/test/project\n",
        );
        fixture.write(
            "processes",
            "10 1 /bin/zsh\n11 10 /bin/bash\n12 11 claude -c\n13 11 /bin/codex --resume\n",
        );
        fixture.write("remote", "remote project's | name|2|1\n");
        fixture.write("choices", "");
        fixture.tool("hostname", "printf 'laptop\\n'");
        fixture.tool(
            "tmux",
            r#"
case "$1" in
    list-panes) /bin/cat "$FIXTURE/panes"; exit "${PANES_STATUS:-0}" ;;
    has-session)
        if test -f "$FIXTURE/sessions"; then /usr/bin/grep -qxF "${3#=}" "$FIXTURE/sessions"; exit $?; fi
        exit "${HAS_SESSION:-0}" ;;
    new-session) case " $* " in *" -P "*) printf '$9\n' ;; esac ;;
esac
"#,
        );
        fixture.tool("ps", "/bin/cat \"$FIXTURE/processes\"");
        fixture.tool(
            "ssh",
            r#"
case "$1" in
    -o) /bin/cat "$FIXTURE/remote" ;;
esac
"#,
        );
        fixture.tool(
            "gum",
            r#"
case "$1" in
    input) printf '%s\n' "$INPUT" ;;
    confirm) exit "${CONFIRM_STATUS:-1}" ;;
esac
"#,
        );
        fixture.tool(
            "fzf",
            r#"
/bin/cat > "$FIXTURE/fzf-input"
/bin/cat "$FIXTURE/fzf-input" >> "$FIXTURE/fzf-all"
expect=no
for arg in "$@"; do case "$arg" in --expect=*) expect=yes ;; esac; done
count=0
if test -f "$FIXTURE/choice-count"; then read -r count < "$FIXTURE/choice-count"; fi
count=$((count + 1))
printf '%s\n' "$count" > "$FIXTURE/choice-count"
i=0
while IFS= read -r key; do
    i=$((i + 1))
    if test "$i" = "$count" && test -n "$key"; then
        # A choice may carry the key that accepted it: "ctrl-a|freq:bcc".
        pressed="${EXPECT_KEY:-}"
        case "$key" in *"|"*) pressed="${key%%|*}"; key="${key#*|}" ;; esac
        if test "$expect" = yes; then printf '%s\n' "$pressed"; fi
        printf '%s\tselected row\n' "$key"
        exit 0
    fi
done < "$FIXTURE/choices"
exit 130
"#,
        );
        fixture.tool("zoxide", "exit 0");
        fixture
    }

    fn write(&self, name: &str, value: &str) {
        fs::write(self.root.join(name), value).unwrap();
    }

    fn tool(&self, name: &str, script: &str) {
        let path = self.root.join("bin").join(name);
        fs::write(&path, format!("#!/bin/sh\nprintf '%s\\0' \"$@\" >> \"$FIXTURE/{name}-args\"\nprintf '\\n' >> \"$FIXTURE/{name}-args\"\n{script}\n")).unwrap();
        fs::set_permissions(path, fs::Permissions::from_mode(0o755)).unwrap();
    }

    fn command(&self) -> Command {
        let mut command = Command::new(env!("CARGO_BIN_EXE_hev-pick"));
        command
            .env_clear()
            .env("PATH", self.root.join("bin"))
            .env("FIXTURE", &self.root)
            .env("TMUX_PICKER_PS", "1")
            .env("HOME", "/home/test")
            .env("HEV_CONFIG", self.root.join("config.toml"))
            .env("XDG_STATE_HOME", &self.root)
            .env("USER", "test")
            .env("TMUX", "test-socket")
            .env("TMUX_DESKTOP", "desktop")
            .env("TMUX_LAPTOP", "laptop");
        command
    }

    fn log(&self, tool: &str) -> String {
        fs::read_to_string(self.root.join(format!("{tool}-args"))).unwrap_or_default()
    }

    fn run(&self, args: &[&str]) -> Output {
        let output = self.command().args(args).output().unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        output
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.root);
    }
}

#[test]
fn list_uses_two_bulk_queries_and_preserves_design() {
    let fixture = Fixture::new();
    let output = fixture.run(&["--emit-list"]);
    let text = String::from_utf8(output.stdout).unwrap();
    // No FOH launcher and no frequents: no "new session" or project rows.
    assert!(text.starts_with("  ▦  agent wall"), "{text}");
    assert!(text.contains("  🔪 KILL AI   Terminate 2 AI process(es)"));
    assert!(
        text.contains("  ▦  agent wall         \x1b[2mall · 1 local agent · ctrl-w"),
        "{text}"
    );
    assert!(text.contains("  ✕  clear tmux         \x1b[2mkill all 1 hev session(s) · ctrl-l"));
    assert!(text.contains("── running · hev ──"));
    assert!(text.contains("  ⬡  project with spaces \x1b[32m●\x1b[0m"));
    assert!(text.contains("\x1b[35mclaude\x1b[0m \x1b[33mcodex\x1b[0m \x1b[34m~/project\x1b[0m"));
    assert!(text.ends_with("  →  REMOTE    Connect to desktop (desktop)\n"));
    assert_eq!(fixture.log("tmux").lines().count(), 1);
    assert_eq!(fixture.log("ps"), "-axww\0-o\0pid=,ppid=,args=\0\n");
}

#[test]
fn empty_server_still_shows_shortcuts() {
    let fixture = Fixture::new();
    fixture.write("panes", "");
    fixture.write("processes", "");
    let output = fixture
        .command()
        .arg("--emit-list")
        .env("PANES_STATUS", "1")
        .output()
        .unwrap();
    assert!(output.status.success());
    let text = String::from_utf8(output.stdout).unwrap();
    assert!(text.contains("resume…"));
    assert!(!text.contains("KILL"));
    assert!(!text.contains("clear tmux"));
    assert!(!text.contains("recent"));
}

#[test]
fn switches_using_stable_id_and_retains_fzf_bindings() {
    let fixture = Fixture::new();
    fixture.write("choices", "$7\n");
    fixture.run(&[]);
    assert!(fixture.log("tmux").ends_with("switch-client\0-t\0$7\0\n"));
    let fzf = fixture.log("fzf");
    for arg in [
        "--height=100%\0",
        "--layout=reverse\0",
        "--pointer=▸\0",
        "--bind=j:down,k:up\0",
        "--with-nth=2..\0",
        "--read0\0",
        "--expect=ctrl-n,ctrl-f,ctrl-g,ctrl-a,ctrl-w,ctrl-r,ctrl-s,ctrl-l\0",
        "--bind=ctrl-x:execute(",
        "--bind=delete:execute(",
        "--bind=bspace:transform:[ -n \"$FZF_QUERY\" ] && echo backward-delete-char || printf ",
        "--kill-session {1}",
        "--emit-items",
    ] {
        assert!(fzf.contains(arg), "{arg}");
    }
}

#[test]
fn attaches_outside_tmux() {
    let fixture = Fixture::new();
    fixture.write("choices", "$7\n");
    assert!(
        fixture
            .command()
            .env_remove("TMUX")
            .output()
            .unwrap()
            .status
            .success()
    );
    assert!(fixture.log("tmux").ends_with("attach\0-t\0$7\0\n"));
}

// With a plain launcher every project row starts the agent through it, so
// the session never sees the cluster; the FOH launcher is not involved.
#[test]
fn project_rows_open_plain_sessions_through_the_plain_launcher() {
    let fixture = Fixture::new();
    let path = fixture.root.join("shell");
    fs::create_dir(&path).unwrap();
    fixture.tool("reception-agent", "exit 99");
    fixture.write("sessions", "");
    fixture.write("choices", "freq:shell\n");
    let output = fixture
        .command()
        .env("TMUX_FREQUENTS", format!("shell {}\n", path.display()))
        .env("TMUX_FOH_LAUNCHER", "reception-agent")
        .env("TMUX_PLAIN_LAUNCHER", "~/shell/scripts/plain-agent")
        .env("TMUX_AGENT", "codex")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    let shown = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    assert!(shown.contains("plain codex"), "{shown}");
    assert!(fixture.log("reception-agent").is_empty());
    let log = fixture.log("tmux");
    assert!(log.contains("new-session\0-d\0-s\0shell\0-c\0"), "{log}");
    assert!(
        log.contains("send-keys\0-t\0$9\0'/home/test/shell/scripts/plain-agent' codex\0Enter\0"),
        "{log}"
    );
    assert!(
        !fixture.log("fzf").contains("ctrl-o"),
        "the FOH toggle is gone"
    );
}

#[test]
fn cancelling_input_and_separators_return_to_picker() {
    let fixture = Fixture::new();
    fixture.write("choices", "separator\nctrl-n|foh-new\n");
    fixture.tool("reception-agent", "exit 99");
    // gum input with no INPUT is a cancelled name.
    let output = fixture
        .command()
        .env("TMUX_FOH_LAUNCHER", "reception-agent")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    assert!(fixture.log("reception-agent").is_empty());
    assert!(!fixture.log("tmux").contains("new-session"));
    assert_eq!(
        fs::read_to_string(fixture.root.join("choice-count"))
            .unwrap()
            .trim(),
        "3"
    );
}

#[test]
fn kill_skips_confirmation_and_uses_id() {
    let fixture = Fixture::new();
    fixture.run(&["--kill-session", "$7"]);
    assert!(fixture.log("gum").is_empty());
    assert!(fixture.log("tmux").contains("kill-session\0-t\0$7\0"));
}

#[test]
fn foh_close_uses_handoff_helper_and_propagates_failure() {
    for success in [true, false] {
        let fixture = Fixture::new();
        fixture.write(
            "panes",
            "$7\x1ffoh-hev\x1f0\x1f100\x1f1\x1f1\x1f10\x1ffoh\x1f/home/test/workspace\n",
        );
        fixture.tool(
            "tmux-picker-close.py",
            if success { "exit 0" } else { "exit 1" },
        );
        let output = fixture
            .command()
            .env("TMUX_PICKER_SCRIPT_DIR", fixture.root.join("bin"))
            .args(["--kill-session", "$7"])
            .output()
            .unwrap();
        assert_eq!(output.status.success(), success);
        assert_eq!(fixture.log("tmux-picker-close.py"), "$7\0\n");
        assert!(!fixture.log("tmux").contains("kill-session"));
    }
}

#[test]
fn kill_ignores_shortcuts_and_disappeared_sessions() {
    let fixture = Fixture::new();
    fixture.run(&["--kill-session", "workspace"]);
    assert!(fixture.log("tmux").is_empty());
    fixture.run(&["--kill-session", "$99"]);
    assert!(fixture.log("gum").is_empty());
    assert!(!fixture.log("tmux").contains("kill-session"));
}

// Clear tmux kills only the current context's sessions (the client's, or
// with no client the ones that belong to none), after a confirm, never the
// server.
#[test]
fn clear_kills_only_the_current_context_after_confirmation() {
    let panes = [
        "$1\x1fmine\x1f0\x1f100\x1f1\x1f1\x1f10\x1f\x1f/home/test/workspace\n",
        "$2\x1ffoh-bcc\x1f0\x1f100\x1f1\x1f1\x1f11\x1ffoh\x1f/home/test/bcc\n",
        "$3\x1fbcc-notes\x1f0\x1f100\x1f1\x1f1\x1f12\x1f\x1f/home/test/bcc/notes\n",
    ]
    .concat();
    for (client, confirmed, asked, killed, kept) in [
        (
            "",
            false,
            "Close all 1 hev tmux session(s)?",
            &[][..],
            &["$1", "$2", "$3"][..],
        ),
        (
            "",
            true,
            "Close all 1 hev tmux session(s)?",
            &["$1"][..],
            &["$2", "$3"][..],
        ),
        (
            "bcc",
            true,
            "Close all 2 bcc tmux session(s), telling the Expediter about 1 FOH?",
            &["$2", "$3"][..],
            &["$1"][..],
        ),
    ] {
        let fixture = Fixture::new();
        fixture.write("panes", &panes);
        fixture.tool(
            "tmux-picker-close.py",
            "for id in \"$@\"; do tmux kill-session -t \"$id\"; done",
        );
        fs::create_dir_all(fixture.root.join("state/tmux-picker")).unwrap();
        fixture.write("state/tmux-picker/client", &format!("{client}\n"));
        fixture.write("choices", "kill-tmux\n");
        let output = fixture
            .command()
            .env("XDG_STATE_HOME", fixture.root.join("state"))
            .env("TMUX_CLIENTS", "bcc /home/test/bcc\n")
            .env("TMUX_PICKER_SCRIPT_DIR", fixture.root.join("bin"))
            .env("CONFIRM_STATUS", if confirmed { "0" } else { "1" })
            .output()
            .unwrap();
        assert!(output.status.success());
        let gum = fixture.log("gum");
        assert!(gum.contains(asked), "{gum}");
        let log = fixture.log("tmux");
        assert!(!log.contains("kill-server"), "{log}");
        for id in killed {
            assert!(log.contains(&format!("kill-session\0-t\0{id}\0")), "{log}");
        }
        for id in kept {
            assert!(!log.contains(&format!("kill-session\0-t\0{id}\0")), "{log}");
        }
    }
}

#[test]
fn remote_floor_opens_plain_login_and_named_sessions_are_quoted() {
    for floor in [false, true] {
        let fixture = Fixture::new();
        fixture.write(
            "choices",
            if floor {
                "remote\nfloor\n"
            } else {
                "remote\nremote-0\n"
            },
        );
        fixture.run(&[]);
        let log = fixture.log("tmux");
        assert!(log.contains("new-window\0-n\0"));
        assert!(log.contains("env\0TERM=xterm-256color\0ssh\0-t\0-o\0StrictHostKeyChecking=accept-new\0--\0test@desktop\0"));
        if floor {
            assert!(!log.contains("tmux new-session"));
        } else {
            assert!(log.contains("tmux new-session -A -s 'remote project'\\''s | name'\0"));
        }
    }
}

#[test]
fn reload_reads_fresh_state() {
    let fixture = Fixture::new();
    let first = String::from_utf8(fixture.run(&["--emit-items"]).stdout).unwrap();
    assert!(first.contains("$7\t  ⬡  project with spaces"));
    fixture.write(
        "panes",
        "$9\x1fnew session\x1f0\x1f0\x1f1\x1f1\x1f90\x1f\x1f/new\n",
    );
    let second = String::from_utf8(fixture.run(&["--emit-items"]).stdout).unwrap();
    assert!(!second.contains("$7\t"));
    assert!(second.contains("$9\t  ⬡  new session"));
}

const FREQUENTS: &str = "# frequents\nbcc  /home/test/project with spaces\nlyr  ~/workspace/lyr\n";

#[test]
fn frequents_lead_the_list_and_open_the_agent_under_the_next_number() {
    let fixture = Fixture::new();
    fs::create_dir(fixture.root.join("project with spaces")).unwrap();
    let path = fixture.root.join("project with spaces");
    let frequents = format!("bcc  {}\nlyr  ~/workspace/lyr\n", path.display());
    // bcc, bcc-2 and a named bcc-auth are open; bcc-3 is the next free number.
    fixture.write("sessions", "bcc\nbcc-2\nbcc-auth\nlyr-ics\n");
    fixture.write(
        "panes",
        &[
            "$1\x1fbcc",
            "$2\x1fbcc-2",
            "$3\x1fbcc-auth",
            "$4\x1flyr-ics",
        ]
        .iter()
        .map(|s| format!("{s}\x1f0\x1f100\x1f1\x1f1\x1f10\x1f\x1f/x\n"))
        .collect::<String>(),
    );
    fixture.write("choices", "freq:bcc\n");
    let output = fixture
        .command()
        .env("TMUX_FREQUENTS", &frequents)
        .env("TMUX_AGENT", "codex")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    let shown = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    let bcc = shown.find("freq:bcc\t  ✦  bcc").expect("bcc row");
    let lyr = shown.find("freq:lyr\t  ✦  lyr").expect("lyr row");
    let resume = shown.find("resume\t").expect("resume row");
    assert!(bcc < lyr && lyr < resume, "{shown}");
    assert!(shown.contains("codex · 3 open"), "{shown}");
    assert!(shown.contains("~/workspace/lyr"), "{shown}");
    let log = fixture.log("tmux");
    assert!(
        log.contains(&format!(
            "new-session\0-d\0-s\0bcc-3\0-c\0{}\0-P\0-F\0#{{session_id}}\0",
            path.display()
        )),
        "{log}"
    );
    assert!(log.contains("send-keys\0-t\0$9\0codex\0Enter\0"), "{log}");
    assert!(log.ends_with("switch-client\0-t\0$9\0\n"), "{log}");
    assert!(fixture.log("gum").is_empty());
}

// The shell row is a directory drop: a shell in TMUX_SHELL_DIR (home by
// default), no agent.
#[test]
fn shell_row_opens_a_shell_without_an_agent() {
    let fixture = Fixture::new();
    let path = fixture.root.join("home");
    fs::create_dir(&path).unwrap();
    fixture.write("sessions", "");
    fixture.write("choices", "freq:shell\n");
    let output = fixture
        .command()
        .env("HOME", &path)
        .env("TMUX_FREQUENTS", "shell ~\n")
        .env("TMUX_PLAIN_LAUNCHER", "plain-agent")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    let shown = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    assert!(
        shown.contains("freq:shell\t  ⚡  shell              \x1b[2mshell "),
        "{shown}"
    );
    let log = fixture.log("tmux");
    assert!(
        log.contains(&format!(
            "new-session\0-d\0-s\0shell\0-c\0{}\0",
            path.display()
        )),
        "{log}"
    );
    assert!(!log.contains("send-keys"), "{log}");
    assert!(log.ends_with("switch-client\0-t\0$9\0\n"), "{log}");
}

// The floor is one keystroke from anywhere: ctrl-f on any row, or enter on
// the floor row at the foot of the list, opens the remote machine's landing
// screen without a trip through the remote picker.
#[test]
fn ctrl_f_and_the_floor_row_open_the_remote_landing_screen() {
    for hotkey in [false, true] {
        let fixture = Fixture::new();
        fixture.write("choices", if hotkey { "$7\n" } else { "floor\n" });
        let mut command = fixture.command();
        if hotkey {
            command.env("EXPECT_KEY", "ctrl-f");
        }
        let output = command.output().unwrap();
        assert!(output.status.success(), "{:?}", output);
        let log = fixture.log("tmux");
        assert!(
            log.contains("new-window\0-n\0desktop\0env\0TERM=xterm-256color\0ssh\0-t\0"),
            "{log}"
        );
        assert!(log.ends_with("--\0test@desktop\0\n"), "{log}");
        assert!(!log.contains("switch-client"), "{log}");
        // Straight there: the remote session list was never fetched.
        assert!(fixture.log("ssh").is_empty(), "the remote picker ran");
    }
}

// A project with a reception theme opens the table (the shell launcher starts it if it
// isn't running) when there is no personal launcher (the mini); ctrl-n is the way past it to a plain session, and a project
// no theme claims (shell) stays plain.
#[test]
fn enter_on_a_project_with_a_table_opens_the_table() {
    for (choice, plain) in [
        ("freq:lyr", false),
        ("ctrl-n|freq:lyr", true),
        ("freq:shell", true),
    ] {
        let fixture = Fixture::new();
        fs::create_dir(fixture.root.join("lyr")).unwrap();
        fs::create_dir(fixture.root.join("shell")).unwrap();
        fixture.tool("reception-agent", "exit 0");
        fixture.write("sessions", "");
        fixture.write("choices", &format!("{choice}\n"));
        let root = fixture.root.display();
        let output = fixture
            .command()
            .env(
                "TMUX_FREQUENTS",
                format!("lyr {root}/lyr\nshell {root}/shell\n"),
            )
            .env("TMUX_TABLES", format!("lyr ≋ {root}/lyr\n"))
            .env("TMUX_PICKER_SCRIPT_DIR", fixture.root.join("bin"))
            .env("INPUT", "lyr-plain")
            .env("TMUX_AGENT", "claude")
            .output()
            .unwrap();
        assert!(output.status.success(), "{:?}", output);
        let shown = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
        assert!(shown.contains("freq:lyr\t  ≋  lyr"), "{shown}");
        assert!(shown.contains("foh-lyr · new"), "{shown}");
        assert!(shown.contains("freq:shell\t  ✦  shell"), "{shown}");
        assert!(fixture.log("fzf").contains("enter open · ctrl-n named"));
        assert!(
            !fixture.log("fzf").contains("ctrl-o "),
            "no launcher, no toggle"
        );
        let log = fixture.log("tmux");
        if plain {
            assert!(log.contains("send-keys\0-t\0$9\0claude\0Enter\0"), "{log}");
        } else {
            assert_eq!(
                fixture.log("reception-agent"),
                "--agent\0claude\0--session\0foh-lyr\0\n"
            );
            assert!(!log.contains("new-session"), "{log}");
        }
    }
}

#[test]
fn ctrl_n_names_a_project_session_and_joins_one_that_exists() {
    for exists in [false, true] {
        let fixture = Fixture::new();
        fs::create_dir(fixture.root.join("project with spaces")).unwrap();
        let path = fixture.root.join("project with spaces");
        fixture.write("sessions", if exists { "bcc\nbcc-auth\n" } else { "bcc\n" });
        fixture.write("choices", "freq:bcc\n");
        let output = fixture
            .command()
            .env("TMUX_FREQUENTS", format!("bcc  {}\n", path.display()))
            .env("EXPECT_KEY", "ctrl-n")
            .env("INPUT", "bcc-auth")
            .env("TMUX_AGENT", "claude")
            .output()
            .unwrap();
        assert!(output.status.success(), "{:?}", output);
        assert!(fixture.log("gum").contains("input\0"));
        assert!(fixture.log("gum").contains("--value=bcc-\0"));
        let log = fixture.log("tmux");
        if exists {
            assert!(!log.contains("new-session"), "{log}");
            assert!(log.ends_with("switch-client\0-t\0=bcc-auth\0\n"), "{log}");
        } else {
            assert!(log.contains("new-session\0-d\0-s\0bcc-auth\0-c\0"), "{log}");
            assert!(log.contains("send-keys\0-t\0$9\0claude\0Enter\0"), "{log}");
            assert!(log.ends_with("switch-client\0-t\0$9\0\n"), "{log}");
        }
    }
}

// ctrl-a is the way out of a plan that has run out of credits: it cycles the
// agent, redraws, and the choice outlives the picker that made it.
#[test]
fn ctrl_a_cycles_the_agent_and_remembers_it() {
    let fixture = Fixture::new();
    fs::create_dir(fixture.root.join("project with spaces")).unwrap();
    let path = fixture.root.join("project with spaces");
    fixture.write("sessions", "");
    // First pass presses ctrl-a on a row; the second opens the project with
    // whatever the toggle landed on.
    fixture.write("choices", "ctrl-a|freq:bcc\nfreq:bcc\n");
    let output = fixture
        .command()
        .env("TMUX_FREQUENTS", format!("bcc  {}\n", path.display()))
        .env("XDG_STATE_HOME", &fixture.root)
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    let fzf = fixture.log("fzf");
    assert!(fzf.contains("--header=enter open"), "{fzf}");
    assert!(fzf.contains("ctrl-a harness: claude"), "{fzf}");
    assert!(fzf.contains("ctrl-a harness: codex"), "{fzf}");
    assert!(
        fixture
            .log("tmux")
            .contains("send-keys\0-t\0$9\0codex\0Enter\0"),
        "{}",
        fixture.log("tmux")
    );
    assert_eq!(
        fs::read_to_string(fixture.root.join("tmux-picker/agent")).unwrap(),
        "codex\n"
    );
}

// A remembered agent outranks TMUX_AGENT: the toggle is the newer decision.
#[test]
fn a_remembered_agent_wins_over_the_configured_one() {
    let fixture = Fixture::new();
    fs::create_dir(fixture.root.join("project with spaces")).unwrap();
    let path = fixture.root.join("project with spaces");
    fs::create_dir_all(fixture.root.join("tmux-picker")).unwrap();
    fs::write(fixture.root.join("tmux-picker/agent"), "claude\n").unwrap();
    fixture.write("sessions", "");
    fixture.write("choices", "freq:bcc\n");
    let output = fixture
        .command()
        .env("TMUX_FREQUENTS", format!("bcc  {}\n", path.display()))
        .env("XDG_STATE_HOME", &fixture.root)
        .env("TMUX_AGENT", "codex")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    assert!(
        fixture
            .log("tmux")
            .contains("send-keys\0-t\0$9\0claude\0Enter\0"),
        "{}",
        fixture.log("tmux")
    );
}

#[test]
fn a_missing_project_folder_returns_to_the_picker() {
    let fixture = Fixture::new();
    fixture.write("choices", "freq:lyr\n");
    let output = fixture
        .command()
        .env("TMUX_FREQUENTS", FREQUENTS)
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    assert!(
        fixture
            .log("gum")
            .contains("Directory not found: /home/test/workspace/lyr\0")
    );
    assert!(!fixture.log("tmux").contains("new-session"));
    assert_eq!(
        fs::read_to_string(fixture.root.join("choice-count"))
            .unwrap()
            .trim(),
        "2"
    );
}

#[test]
fn foreman_row_and_hotkey_attach_directly_inside_and_outside_tmux() {
    let remote_command = "exec \"$HOME/workspace/factory-pro/foreman/foreman-desk\" attach";
    for in_tmux in [false, true] {
        for hotkey in [false, true] {
            let fixture = Fixture::new();
            fixture.write("choices", if hotkey { "floor\n" } else { "foreman\n" });
            let mut command = fixture.command();
            command.env("TMUX_FOREMAN_COMMAND", remote_command);
            if !in_tmux {
                command.env_remove("TMUX");
            }
            if hotkey {
                command.env("EXPECT_KEY", "ctrl-g");
            }
            let output = command.output().unwrap();
            assert!(output.status.success(), "{output:?}");
            let menu = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
            assert!(menu.contains("foreman\t"), "{menu}");
            assert!(fixture.log("fzf").contains("ctrl-g foreman"));
            let log = fixture.log(if in_tmux { "tmux" } else { "ssh" });
            assert!(
                log.ends_with(&format!("--\0test@desktop\0{remote_command}\0\n")),
                "{log}"
            );
            assert!(!log.contains("tmux new-session"), "{log}");
            if in_tmux {
                assert!(log.contains("new-window\0"), "{log}");
                assert!(fixture.log("ssh").is_empty(), "remote browser ran");
            }
        }
    }
}

#[test]
fn foreman_entry_requires_a_remote_and_a_command() {
    for remote in [false, true] {
        for configured in [false, true] {
            let fixture = Fixture::new();
            let mut command = fixture.command();
            command.arg("--emit-items");
            if !remote {
                command.env("TMUX_DESKTOP", "");
            }
            if configured {
                command.env("TMUX_FOREMAN_COMMAND", "foreman-desk attach");
            }
            let output = command.output().unwrap();
            assert!(output.status.success());
            let menu = String::from_utf8(output.stdout).unwrap();
            assert_eq!(menu.contains("foreman\t"), remote && configured, "{menu}");
        }
    }
}

#[test]
fn ctrl_w_opens_the_wall_from_any_row() {
    // ctrl-w from any row, or enter on the agent wall row.
    for choice in ["ctrl-w|$7", "wall"] {
        let fixture = Fixture::new();
        fixture.write("choices", &format!("{choice}\n"));
        // The wall needs a real terminal, which the fixture lacks, so it stops
        // right after asking tmux which pane to focus first.
        let output = fixture.command().output().unwrap();
        assert!(!output.status.success());
        let tmux = fixture.log("tmux");
        assert!(
            tmux.contains("display-message\0-p\0#{pane_id}\0"),
            "{choice}"
        );
        assert!(!tmux.contains("switch-client"));
        assert!(fixture.log("fzf").contains("ctrl-w wall"));
    }
}

#[test]
fn resume_uses_exact_conversation_and_original_directory() {
    let fixture = Fixture::new();
    fixture.write("choices", "resume\n0\nresume\n");
    fixture.write("sessions", "");
    let directory = fixture.root.join("project with spaces");
    fs::create_dir(&directory).unwrap();
    fixture.write("history", &format!("codex\t01a1213c-3352-77c1-9eaf-84bb5174501a\t{}\tA recovered conversation\tOct 09 09:15\tmain\tFirst prompt\t\n", directory.display()));
    fixture.tool("python3", "/bin/cat \"$FIXTURE/history\"");
    fixture.run(&[]);
    let calls = fixture.log("tmux");
    assert!(calls.contains(&format!("-c\0{}\0", directory.display())));
    assert!(calls.contains("codex resume '01a1213c-3352-77c1-9eaf-84bb5174501a'\0Enter"));
    assert!(calls.contains("switch-client\0-t\0$9"));
    assert!(fixture.log("fzf").contains("--wrap=word"));
}

// Saved conversations are drawn like running sessions: project, live dot,
// age, agent and folder, then title and last prompt.
#[test]
fn resume_rows_look_like_running_sessions() {
    let fixture = Fixture::new();
    fixture.write("choices", "resume\n");
    fixture.write("history", "codex\t01a1213c-3352-77c1-9eaf-84bb5174501a\t/home/test/workspace/lyr\tShip the docs\tOct 09 09:15\tmain\tShip the docs site. Then the rest.\t$7\t0\tShip the docs\tShip the docs site.\n");
    fixture.tool("python3", "/bin/cat \"$FIXTURE/history\"");
    fixture.run(&[]);
    let shown = fs::read_to_string(fixture.root.join("fzf-all")).unwrap();
    let row = shown
        .split('\0')
        .find(|r| r.starts_with("0\t"))
        .expect("row");
    assert!(
        row.starts_with("0\t  ⬡  lyr                \x1b[32m●\x1b[0m "),
        "{row:?}"
    );
    assert!(
        row.contains("\x1b[33mcodex\x1b[0m \x1b[34m~/workspace/lyr\x1b[0m"),
        "{row:?}"
    );
    assert!(
        row.ends_with("\n        \x1b[2mShip the docs site.\x1b[0m"),
        "{row:?}"
    );
}

#[test]
fn resume_attaches_to_live_thread_without_starting_an_agent() {
    let fixture = Fixture::new();
    fixture.write("choices", "resume\n0\nresume\n");
    fixture.write("history", "claude\tcccb1b1f-95e5-4137-92f2-0a01823ce158\t/tmp\tLive conversation\tOct 09\tmain\tprompt\t$7\n");
    fixture.tool("python3", "/bin/cat \"$FIXTURE/history\"");
    fixture.run(&[]);
    let calls = fixture.log("tmux");
    assert!(calls.contains("switch-client\0-t\0$7"));
    assert!(!calls.contains("new-session"));
    assert!(!calls.contains("send-keys"));
}

#[test]
fn host_details_are_read_only_and_replace_remote_controls() {
    let fixture = Fixture::new();
    // ctrl-s goes straight to the one server's sessions.
    fixture.write("choices", "ctrl-s|$7\n0\nback\nback\n");
    // The picker draws from the helper's saved check, never the network.
    fs::create_dir_all(fixture.root.join("tmux-picker")).unwrap();
    fixture.write("tmux-picker/hosts.tsv", "host\tmini\tonline\t1 running\t1\tapple\nsession\tmini\tabc123\trunning\thev/project\tclaude\tWork in progress\tOct 09\tLast result\n");
    let output = fixture
        .command()
        .env("XDG_STATE_HOME", &fixture.root)
        .env("TMUX_STATUS_HOSTS", "mini mini")
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let calls = fixture.log("tmux");
    assert!(!calls.contains("new-session"));
    assert!(!calls.contains("send-keys"));
    assert!(!calls.contains("switch-client"));
    assert!(fixture.log("ssh").is_empty());
    let menu = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    assert!(
        fixture.log("fzf").contains("--footer="),
        "servers are in the footer"
    );
    assert!(fixture.log("fzf").contains("mini"));
    assert!(fixture.log("fzf").contains("ctrl-s servers"));
    assert!(
        fixture.log("fzf").contains("bg-transform-footer("),
        "footer refreshes in the background"
    );
    assert!(
        fixture.log("fzf").contains("bg-transform("),
        "list refreshes in the background"
    );
    assert!(!menu.contains("floor\t"));
    assert!(!menu.contains("foreman\t"));
    assert!(!menu.contains("remote\t"));
}

// "new session" is the one front-of-house row: each Enter starts the next
// free foh-hev through the personal launcher, with no table (the FOH routes
// the work itself), in TMUX_FOH_DIR and the ctrl-a harness. ctrl-n names it.
// Running FOH sessions (@peers-role foh) are counted and marked.
#[test]
fn new_session_starts_front_of_house_through_the_personal_launcher() {
    for (open, choice, expected, note) in [
        ("", "foh-new", "foh-hev", "front of house · codex"),
        (
            "foh-hev\nfoh-hev-2\n",
            "foh-new",
            "foh-hev-3",
            "front of house · codex · 2 open",
        ),
        ("", "ctrl-n|foh-new", "foh-auth", "front of house · codex"),
    ] {
        let fixture = Fixture::new();
        let desk = fixture.root.join("desk");
        fs::create_dir(&desk).unwrap();
        fixture.tool(
            "reception-agent",
            "printf '%s %s %s\\n' \"${FOH_TABLE:-none}\" \"$*\" \"$PWD\" >> \"$FIXTURE/launched\"",
        );

        fixture.write("sessions", open);
        fixture.write(
            "panes",
            &open
                .lines()
                .enumerate()
                .map(|(i, name)| {
                    format!("${i}\x1f{name}\x1f0\x1f100\x1f1\x1f1\x1f9{i}\x1ffoh\x1f/tmp\n")
                })
                .collect::<String>(),
        );
        fixture.write("choices", &format!("{choice}\n"));
        let output = fixture
            .command()
            .env("TMUX_FOH_LAUNCHER", "reception-agent")
            .env("TMUX_FOH_DIR", &desk)
            .env("TMUX_AGENT", "codex")
            .env("INPUT", "foh-auth")
            .output()
            .unwrap();
        assert!(output.status.success(), "{:?}", output);
        let launched = fs::read_to_string(fixture.root.join("launched")).unwrap();
        assert_eq!(
            launched.trim(),
            format!(
                "none --agent codex --session {expected} {}",
                desk.canonicalize().unwrap().display()
            )
        );

        assert!(!fixture.log("tmux").contains("new-session"));
        let raw = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
        // Compare what is visible: strip the colour codes.
        let mut shown = String::new();
        let mut chars = raw.chars();
        while let Some(c) = chars.next() {
            if c == '\x1b' {
                chars.by_ref().find(|&c| c == 'm');
            } else {
                shown.push(c);
            }
        }
        assert!(
            shown.contains(&format!("foh-new\t  \u{f088d}  new session        {note}")),
            "{shown}"
        );
        if !open.is_empty() {
            assert!(shown.contains("  \u{f088d}  foh-hev-2"), "{shown}");
        }
    }
}

// A running session's row carries what it is about on a second line: the
// conversation's title and the last prompt typed into it.
#[test]
fn running_sessions_show_their_title_and_opening_sentence() {
    let fixture = Fixture::new();
    fixture.write(
        "describe",
        "desc\t$7\tclaude\tTmux picker rework\tMake the picker built around front of house.\n",
    );
    fixture.tool("python3", "/bin/cat \"$FIXTURE/describe\"");
    let items = String::from_utf8(fixture.run(&["--emit-items"]).stdout).unwrap();
    let row = items
        .split('\0')
        .find(|row| row.starts_with("$7\t"))
        .expect("session row");
    assert!(
        row.ends_with("\n        Tmux picker rework \x1b[2m· Make the picker built around front of house.\x1b[0m"),
        "{row:?}"
    );
}

// The footer gives each server its OS icon and how many agents are active.
#[test]
fn footer_shows_each_server_with_its_icon_and_working_sessions() {
    let fixture = Fixture::new();
    fixture.write(
        "hosts",
        "host\tmini\tonline\t1 done\t3\tapple\nhost\toven\tonline\tnone\t2\twindows\nhost\twin-oven\tunreachable\tSSH unavailable\t\twindows\n",
    );
    fixture.tool("python3", "/bin/cat \"$FIXTURE/hosts\"");
    let output = fixture
        .command()
        .arg("--emit-list")
        .env(
            "TMUX_STATUS_HOSTS",
            "mini mini apple\noven oven windows\nwin-oven hev@win-oven windows",
        )
        .output()
        .unwrap();
    assert!(output.status.success());
    let text = String::from_utf8(output.stdout).unwrap();
    assert!(
        text.contains("\x1b[32m\u{f179}\x1b[0m mini \x1b[2m3 active\x1b[0m"),
        "{text}"
    );
    assert!(
        text.contains("\x1b[32m\u{f17a}\x1b[0m oven \x1b[2m2 active\x1b[0m"),
        "{text}"
    );
    assert!(
        !text.contains("win-oven"),
        "client host must be hidden: {text}"
    );
}

// ctrl-o picks a client, remembered across pickers; "new session" then starts
// foh-NAME (numbered) in the client's folder, with FOH_CLIENT for its login.
#[test]
fn client_mode_starts_numbered_client_sessions_in_its_folder() {
    let fixture = Fixture::new();
    let path = fixture.root.join("bristlecone");
    fs::create_dir(&path).unwrap();
    fixture.tool(
        "reception-agent",
        r#"printf '%s|%s|%s\n' "${FOH_CLIENT:-}" "${FOH_TABLE:-}" "$PWD" > "$FIXTURE/foh-env""#,
    );
    fixture.write("sessions", "foh-bcc\n");
    fixture.write("choices", "ctrl-o|foh-new\nfoh-new\n");
    let output = fixture
        .command()
        .env("TMUX_CLIENTS", format!("bcc {}\n", path.display()))
        .env("TMUX_FOH_LAUNCHER", "reception-agent")
        .env("XDG_STATE_HOME", &fixture.root)
        .env("TMUX_AGENT", "claude")
        .output()
        .unwrap();
    assert!(output.status.success(), "{:?}", output);
    assert!(fixture.log("fzf").contains("ctrl-o"));
    let shown = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    assert!(shown.contains("front of house · bcc · claude"), "{shown}");
    assert!(
        fixture
            .log("reception-agent")
            .contains("--session\0foh-bcc-2\0")
    );
    let env = fs::read_to_string(fixture.root.join("foh-env")).unwrap();
    let real = fs::canonicalize(&path).unwrap();
    assert_eq!(env.trim(), format!("bcc|bcc|{}", real.display()));
    let state = fs::read_to_string(fixture.root.join("tmux-picker/client")).unwrap();
    assert_eq!(state.trim(), "bcc");
}

#[test]
fn client_context_hides_archive_and_new_client() {
    let fixture = Fixture::new();
    fs::create_dir_all(fixture.root.join("tmux-picker")).unwrap();
    for client in ["", "bcc"] {
        fixture.write("tmux-picker/client", client);
        let output = fixture
            .command()
            .arg("--emit-list")
            .env("XDG_STATE_HOME", &fixture.root)
            .env("TMUX_CLIENTS", "bcc /clients/bcc")
            .env("TMUX_ARCHIVE", "old /clients/old")
            .env("TMUX_FOH_LAUNCHER", "/reception-agent")
            .output()
            .unwrap();
        assert!(output.status.success());
        let text = String::from_utf8(output.stdout).unwrap();
        assert_eq!(text.contains("new workspace"), client.is_empty(), "{text}");
        assert_eq!(
            text.contains("past workspaces"),
            client.is_empty(),
            "{text}"
        );
        assert_eq!(text.contains("/clients/old"), false);
    }
}

#[test]
fn background_footer_reads_active_client_and_hides_other_hosts() {
    let fixture = Fixture::new();
    fs::create_dir_all(fixture.root.join("tmux-picker")).unwrap();
    fixture.tool("python3", "printf '%s' \"$TMUX_PICKER_CLIENT\" > \"$FIXTURE/context\"; printf 'host\\tmini\\tonline\\tready\\t1\\tapple\\nhost\\twin-oven\\tonline\\tready\\t1\\twindows\\n'");
    for client in ["", "bcc"] {
        fixture.write("tmux-picker/client", client);
        let output = fixture
            .command()
            .arg("--emit-footer")
            .env("XDG_STATE_HOME", &fixture.root)
            .env("TMUX_CLIENTS", "bcc /clients/bcc")
            .env("TMUX_STATUS_HOSTS", "cluster")
            .output()
            .unwrap();
        assert!(output.status.success());
        assert_eq!(
            fs::read_to_string(fixture.root.join("context")).unwrap(),
            client
        );
        let text = String::from_utf8(output.stdout).unwrap();
        assert_eq!(text.contains("mini"), client.is_empty());
        assert_eq!(text.contains("win-oven"), !client.is_empty());
    }
}

#[test]
fn kit_reception_uses_workspace_and_native_close_without_shell_scripts() {
    let fixture = Fixture::new();
    fixture.write("sessions", "");
    fixture.write("choices", "client:acme\n");
    fixture.tool("hev", "exit 0");
    let command = || {
        let mut cmd = fixture.command();
        cmd.env("HEV_PICK_HEV", fixture.root.join("bin/hev"))
            .env("TMUX_FOH_LAUNCHER", "@kit")
            .env("TMUX_CLIENTS", format!("acme {}", fixture.root.display()))
            .env("TMUX_AGENT", "codex");
        cmd
    };
    assert!(command().output().unwrap().status.success());
    let log = fixture.log("tmux");
    assert!(log.contains("HEV_WORKSPACE=acme\0"));
    assert!(log.contains("pick-agent\0codex\0"));
    assert!(log.contains("@peers-role\0foh\0"));
    assert!(fixture.log("fzf").contains("ctrl-o workspace: hev"));
    let rows = fs::read_to_string(fixture.root.join("fzf-input")).unwrap();
    assert!(rows.contains("workspaces") && rows.contains("new workspace"));
    assert!(!rows.contains("new client"));
    assert!(
        command()
            .args(["--kill-session", "$7"])
            .output()
            .unwrap()
            .status
            .success()
    );
    assert!(fixture.log("hev").contains("close\0$7\0"));
    assert!(!fixture.log("tmux").contains("kill-session"));
}

#[test]
fn invalid_arguments_do_not_echo_private_values() {
    let fixture = Fixture::new();
    for args in [vec!["/private/marker"], vec!["--wall", "secret-marker"]] {
        let output = fixture.command().args(args).output().unwrap();
        assert!(!output.status.success());
        assert!(!String::from_utf8_lossy(&output.stderr).contains("marker"));
    }
    assert!(fixture.run(&["--help"]).stdout.starts_with(b"hev-pick"));
}
