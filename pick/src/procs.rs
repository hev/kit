//! The process table, read natively on macOS instead of through `ps`, which
//! spends ~25ms on it. Output is `ps -o pid=,ppid=,args=` text, so the parser
//! stays the same. TMUX_PICKER_PS forces `ps` (the tests fake it).
use crate::process::Query;
use std::{io, process::Command, process::Stdio};

pub fn table() -> io::Result<String> {
    #[cfg(target_os = "macos")]
    if std::env::var_os("TMUX_PICKER_PS").is_none()
        && let Some(text) = macos::table()
    {
        return Ok(text);
    }
    let output = Command::new("ps")
        .args(["-axww", "-o", "pid=,ppid=,args="])
        .stderr(Stdio::null())
        .query()?;
    if !output.status.success() {
        return Err(io::Error::other("could not read process snapshot"));
    }
    Ok(String::from_utf8_lossy(&output.stdout).into_owned())
}

#[cfg(target_os = "macos")]
mod macos {
    use std::{
        ffi::{c_int, c_void},
        fmt::Write,
        ptr,
    };

    const PROC_PIDT_SHORTBSDINFO: c_int = 13;
    const CTL_KERN: c_int = 1;
    const KERN_ARGMAX: c_int = 8;
    const KERN_PROCARGS2: c_int = 49;

    /// struct proc_bsdshortinfo from <sys/proc_info.h>.
    #[repr(C)]
    #[derive(Default)]
    struct ShortInfo {
        pid: u32,
        ppid: u32,
        pgid: u32,
        status: u32,
        comm: [u8; 16],
        flags: u32,
        uid: u32,
        gid: u32,
        ruid: u32,
        rgid: u32,
        svuid: u32,
        svgid: u32,
        rfu: u32,
    }

    unsafe extern "C" {
        fn proc_listallpids(buffer: *mut c_void, size: c_int) -> c_int;
        fn proc_pidinfo(
            pid: c_int,
            flavor: c_int,
            arg: u64,
            buffer: *mut c_void,
            size: c_int,
        ) -> c_int;
        fn sysctl(
            name: *mut c_int,
            len: u32,
            old: *mut c_void,
            oldlen: *mut usize,
            new: *mut c_void,
            newlen: usize,
        ) -> c_int;
    }

    pub fn table() -> Option<String> {
        let mut pids = vec![0 as c_int; 8192];
        let bytes = (pids.len() * size_of::<c_int>()) as c_int;
        let count = unsafe { proc_listallpids(pids.as_mut_ptr().cast(), bytes) };
        if count <= 0 {
            return None;
        }
        pids.truncate(count as usize);
        let mut argmax: c_int = 0;
        let mut size = size_of::<c_int>();
        let mut name = [CTL_KERN, KERN_ARGMAX];
        if unsafe {
            sysctl(
                name.as_mut_ptr(),
                2,
                (&raw mut argmax).cast(),
                &mut size,
                ptr::null_mut(),
                0,
            )
        } != 0
        {
            return None;
        }
        let mut buffer = vec![0u8; argmax.max(4096) as usize];
        let mut out = String::with_capacity(pids.len() * 64);
        for pid in pids {
            let mut info = ShortInfo::default();
            let size = size_of::<ShortInfo>() as c_int;
            let read = unsafe {
                proc_pidinfo(pid, PROC_PIDT_SHORTBSDINFO, 0, (&raw mut info).cast(), size)
            };
            if read != size {
                continue;
            }
            let args = args(pid, &mut buffer).unwrap_or_else(|| {
                let end = info.comm.iter().position(|&b| b == 0).unwrap_or(16);
                String::from_utf8_lossy(&info.comm[..end]).into_owned()
            });
            let _ = writeln!(out, "{pid} {} {args}", info.ppid);
        }
        Some(out)
    }

    /// argv joined by spaces, as `ps args` shows it. KERN_PROCARGS2 is argc,
    /// the executable path, NUL padding, then argv; other users' processes
    /// refuse, and fall back to their short name.
    fn args(pid: c_int, buffer: &mut [u8]) -> Option<String> {
        let mut name = [CTL_KERN, KERN_PROCARGS2, pid];
        let mut size = buffer.len();
        if unsafe {
            sysctl(
                name.as_mut_ptr(),
                3,
                buffer.as_mut_ptr().cast(),
                &mut size,
                ptr::null_mut(),
                0,
            )
        } != 0
        {
            return None;
        }
        let data = &buffer[..size];
        let argc = i32::from_ne_bytes(data.get(..4)?.try_into().ok()?) as usize;
        let mut rest = &data[4..];
        let path_end = rest.iter().position(|&b| b == 0)?;
        rest = &rest[path_end..];
        let start = rest.iter().position(|&b| b != 0)?;
        rest = &rest[start..];
        let words: Vec<_> = rest
            .split(|&b| b == 0)
            .take(argc)
            .map(String::from_utf8_lossy)
            .collect();
        (!words.is_empty()).then(|| words.join(" ").replace('\n', " "))
    }
}
