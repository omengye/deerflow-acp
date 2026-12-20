//! Common executable search order and terminal shell conventions.

use std::collections::HashSet;
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

#[cfg(unix)]
use std::{
    ffi::{CStr, OsString},
    mem::MaybeUninit,
    os::unix::ffi::OsStringExt,
};

/// The provider runtime also looks for user-local Node tools on Windows.
#[derive(Clone, Copy)]
pub enum ToolSearch {
    Terminal,
    Provider,
}

impl ToolSearch {
    pub fn directories(
        self,
        shell_path: Option<&OsStr>,
        inherited_path: Option<&OsStr>,
        home: Option<&Path>,
    ) -> Vec<PathBuf> {
        let mut directories = Vec::new();
        for path in [shell_path, inherited_path].into_iter().flatten() {
            directories.extend(std::env::split_paths(path));
        }
        if let Some(home) = home {
            directories.extend(user_tool_directories(home));
            #[cfg(windows)]
            if matches!(self, Self::Provider) {
                directories.push(home.join(".local/bin"));
                if let Some(root) = std::env::var_os("LOCALAPPDATA") {
                    let root = PathBuf::from(root);
                    directories.extend([
                        root.join("Volta/bin"),
                        root.join("pnpm"),
                        root.join("Programs/nodejs"),
                    ]);
                }
            }
        }
        directories.extend(system_tool_directories());
        let mut seen = HashSet::new();
        directories.retain(|entry| seen.insert(entry.clone()));
        directories
    }
}

/// Where per-user package managers put the provider CLIs, in case the
/// inherited `PATH` predates the install.
#[cfg(not(windows))]
fn user_tool_directories(home: &Path) -> Vec<PathBuf> {
    vec![
        home.join(".local/bin"),
        home.join(".bun/bin"),
        home.join(".cargo/bin"),
        home.join(".local/share/mise/shims"),
        home.join(".volta/bin"),
    ]
}

#[cfg(windows)]
fn user_tool_directories(home: &Path) -> Vec<PathBuf> {
    vec![
        // npm's global prefix, where a `claude.cmd` shim lands.
        home.join("AppData/Roaming/npm"),
        home.join(".bun/bin"),
        home.join(".cargo/bin"),
        home.join("scoop/shims"),
        home.join("AppData/Local/Microsoft/WindowsApps"),
    ]
}

#[cfg(not(windows))]
fn system_tool_directories() -> Vec<PathBuf> {
    vec![
        PathBuf::from("/opt/homebrew/bin"),
        PathBuf::from("/usr/local/bin"),
        PathBuf::from("/usr/bin"),
        PathBuf::from("/bin"),
        PathBuf::from("/usr/sbin"),
        PathBuf::from("/sbin"),
    ]
}

#[cfg(windows)]
fn system_tool_directories() -> Vec<PathBuf> {
    let mut directories = Vec::new();
    if let Some(program_files) = std::env::var_os("ProgramFiles") {
        directories.push(PathBuf::from(program_files).join("nodejs"));
    }
    if let Some(system_root) = std::env::var_os("SystemRoot") {
        let system32 = PathBuf::from(system_root).join("System32");
        directories.push(system32.join("WindowsPowerShell/v1.0"));
        directories.push(system32);
    }
    directories
}

#[cfg(not(windows))]
pub fn default_terminal_shell_fallback() -> PathBuf {
    PathBuf::from("/bin/sh")
}

#[cfg(windows)]
pub fn default_terminal_shell_fallback() -> PathBuf {
    PathBuf::from("cmd.exe")
}

/// The arguments that open `shell` the way the user's own terminal would.
///
/// A POSIX shell needs `-l` so the login files that set `PATH` are read.
/// Windows applies the environment before the process starts, so there is no
/// login mode to ask for — PowerShell's `-Login` exists on Unix hosts only,
/// and passing it here is an error. Suppressing its banner is the one thing
/// worth saying.
pub fn default_terminal_shell_args(shell: &Path) -> Vec<String> {
    #[cfg(not(windows))]
    {
        let _ = shell;
        vec!["-l".to_owned()]
    }
    #[cfg(windows)]
    {
        let is_powershell = shell
            .file_stem()
            .and_then(|stem| stem.to_str())
            .is_some_and(|stem| {
                stem.eq_ignore_ascii_case("pwsh") || stem.eq_ignore_ascii_case("powershell")
            });
        if is_powershell {
            vec!["-NoLogo".to_owned()]
        } else {
            Vec::new()
        }
    }
}

#[cfg(unix)]
pub fn account_default_shell() -> Option<PathBuf> {
    let suggested_size = unsafe { libc::sysconf(libc::_SC_GETPW_R_SIZE_MAX) };
    let mut buffer_size = if suggested_size > 0 {
        suggested_size as usize
    } else {
        16 * 1024
    };
    loop {
        let mut passwd = MaybeUninit::<libc::passwd>::uninit();
        let mut result = std::ptr::null_mut();
        let mut buffer = vec![0_u8; buffer_size];
        let status = unsafe {
            libc::getpwuid_r(
                libc::geteuid(),
                passwd.as_mut_ptr(),
                buffer.as_mut_ptr().cast(),
                buffer.len(),
                &mut result,
            )
        };
        if status == libc::ERANGE && buffer_size < 1024 * 1024 {
            buffer_size *= 2;
            continue;
        }
        if status != 0 || result.is_null() {
            return None;
        }
        let shell = unsafe { (*result).pw_shell };
        if shell.is_null() {
            return None;
        }
        let bytes = unsafe { CStr::from_ptr(shell) }.to_bytes();
        return (!bytes.is_empty()).then(|| PathBuf::from(OsString::from_vec(bytes.to_vec())));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn paths_keep_the_first_occurrence_and_shell_priority() {
        let login = std::env::join_paths(["login", "overlap"]).unwrap();
        let inherited = std::env::join_paths(["overlap", "inherited"]).unwrap();
        for kind in [ToolSearch::Terminal, ToolSearch::Provider] {
            let paths = kind.directories(Some(&login), Some(&inherited), None);
            assert_eq!(
                &paths[..3],
                ["login", "overlap", "inherited"].map(PathBuf::from)
            );
            assert_eq!(
                paths.iter().filter(|p| *p == Path::new("overlap")).count(),
                1
            );
        }
    }

    #[cfg(windows)]
    #[test]
    fn provider_tools_do_not_change_terminal_shell_resolution() {
        let home = Path::new(r"C:\fixture\profile");
        let terminal = ToolSearch::Terminal.directories(None, None, Some(home));
        let provider = ToolSearch::Provider.directories(None, None, Some(home));
        assert_eq!(&terminal[..5], &provider[..5]);
        assert!(!terminal.contains(&home.join(".local/bin")));
        assert_eq!(provider[5], home.join(".local/bin"));
    }
}
