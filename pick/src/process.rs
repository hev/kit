//! Bound batch queries without polling on the fast path. Interactive programs
//! (fzf, gum, attach) instead live for the duration of the user's interaction.
use std::{
    io::{self, Read},
    process::{Command, Output, Stdio},
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc,
    },
    thread,
    time::Duration,
};

pub trait Query {
    fn query(&mut self) -> io::Result<Output> {
        self.cancellable(&AtomicBool::new(false))
    }
    fn cancellable(&mut self, stop: &AtomicBool) -> io::Result<Output>;
}

impl Query for Command {
    fn cancellable(&mut self, stop: &AtomicBool) -> io::Result<Output> {
        let mut child = self.stdout(Stdio::piped()).stderr(Stdio::null()).spawn()?;
        let stdout = child.stdout.take().unwrap();
        let (tx, rx) = mpsc::channel();
        thread::spawn(move || {
            let mut bytes = Vec::new();
            let result = stdout.take(16 << 20).read_to_end(&mut bytes);
            let _ = tx.send(result.map(|_| bytes));
        });
        let deadline = std::time::Instant::now() + Duration::from_secs(10);
        let mut data = None;
        while !stop.load(Ordering::Relaxed) && std::time::Instant::now() < deadline {
            if data.is_none() {
                match rx.recv_timeout(Duration::from_millis(40)) {
                    Ok(r) => data = Some(r),
                    Err(mpsc::RecvTimeoutError::Timeout) => continue,
                    Err(_) => break,
                }
            }
            if let Some(status) = child.try_wait()? {
                return Ok(Output {
                    status,
                    stdout: data.unwrap()?,
                    stderr: Vec::new(),
                });
            }
            thread::sleep(Duration::from_micros(200));
        }
        let _ = child.kill();
        let _ = child.wait();
        Err(io::ErrorKind::TimedOut.into())
    }
}
