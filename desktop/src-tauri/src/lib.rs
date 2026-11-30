use std::env;
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::Mutex;
use std::thread;
use std::time::{Duration, Instant};

use tauri::{Manager, RunEvent, State};
use tauri_plugin_dialog::DialogExt;

struct BackendRuntime {
    url: String,
    child: Mutex<Option<Child>>,
}

impl BackendRuntime {
    fn shutdown(&self) {
        if let Ok(mut guard) = self.child.lock() {
            if let Some(mut child) = guard.take() {
                let _ = child.kill();
                let _ = child.wait();
            }
        }
    }
}

impl Drop for BackendRuntime {
    fn drop(&mut self) {
        self.shutdown();
    }
}

#[tauri::command]
fn get_backend_url(state: State<'_, BackendRuntime>) -> String {
    state.url.clone()
}

#[tauri::command]
async fn pick_scan_directory(app: tauri::AppHandle) -> Option<String> {
    let picked = tauri::async_runtime::spawn_blocking(move || app.dialog().file().blocking_pick_folder())
        .await
        .ok()
        .flatten()?;
    picked.into_path().ok().map(|p| p.to_string_lossy().into_owned())
}

#[tauri::command]
fn copy_to_clipboard(text: String) -> Result<(), String> {
    #[cfg(target_os = "macos")]
    {
        use std::io::Write;
        let mut child = Command::new("/usr/bin/pbcopy")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .spawn()
            .map_err(|e| format!("spawn pbcopy: {e}"))?;
        if let Some(mut stdin) = child.stdin.take() {
            stdin
                .write_all(text.as_bytes())
                .map_err(|e| format!("write pbcopy stdin: {e}"))?;
        }
        let output = child
            .wait_with_output()
            .map_err(|e| format!("wait pbcopy: {e}"))?;
        if !output.status.success() {
            let err = String::from_utf8_lossy(&output.stderr);
            return Err(format!("pbcopy failed: {}", err.trim()));
        }
        return Ok(());
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = text;
        Err("native clipboard command unavailable on this platform".to_string())
    }
}

fn pick_free_local_addr() -> Result<SocketAddr, String> {
    let listener =
        TcpListener::bind("127.0.0.1:0").map_err(|e| format!("bind ephemeral port: {e}"))?;
    listener
        .local_addr()
        .map_err(|e| format!("inspect ephemeral port: {e}"))
}

fn augmented_path() -> String {
    let existing = env::var("PATH").unwrap_or_default();
    let mut entries: Vec<PathBuf> = env::split_paths(&existing).collect();

    if let Ok(home) = env::var("HOME") {
        let home_path = PathBuf::from(home);
        for rel in [
            ".local/bin",
            ".cargo/bin",
            "go/bin",
            ".volta/bin",
            ".fnm/current/bin",
            ".npm-global/bin",
            ".bun/bin",
        ] {
            let candidate = home_path.join(rel);
            if candidate.is_dir() && !entries.contains(&candidate) {
                entries.push(candidate);
            }
        }
    }

    for sys_dir in [
        "/opt/homebrew/bin",
        "/opt/homebrew/sbin",
        "/usr/local/bin",
        "/usr/local/go/bin",
    ] {
        let candidate = PathBuf::from(sys_dir);
        if candidate.is_dir() && !entries.contains(&candidate) {
            entries.push(candidate);
        }
    }

    env::join_paths(entries)
        .map(|os| os.to_string_lossy().into_owned())
        .unwrap_or(existing)
}

fn is_executable_file(path: &Path) -> bool {
    path.is_file()
}

fn resolve_jtao_binary() -> Result<PathBuf, String> {
    if let Ok(explicit) = env::var("JTAO_BIN") {
        let candidate = PathBuf::from(explicit.trim());
        if is_executable_file(&candidate) {
            return Ok(candidate);
        }
    }

    let mut candidates: Vec<PathBuf> = Vec::new();
    if let Ok(exe) = env::current_exe() {
        if let Some(exe_dir) = exe.parent() {
            candidates.push(exe_dir.join("jtao"));
        }
    }
    if let Ok(home) = env::var("HOME") {
        candidates.push(PathBuf::from(home).join(".local/bin/jtao"));
    }
    // Support running from the jtao repository during development.
    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    if let Some(repo_root) = manifest_dir.parent().and_then(Path::parent) {
        candidates.push(repo_root.join("bin/jtao"));
    }
    candidates.push(PathBuf::from("/opt/homebrew/bin/jtao"));
    candidates.push(PathBuf::from("/usr/local/bin/jtao"));

    for candidate in candidates {
        if is_executable_file(&candidate) {
            return Ok(candidate);
        }
    }

    for dir in env::split_paths(&augmented_path()) {
        let candidate = dir.join("jtao");
        if is_executable_file(&candidate) {
            return Ok(candidate);
        }
    }

    Err("jtao binary not found; run `make install` or set JTAO_BIN".to_string())
}

fn start_local_backend() -> Result<BackendRuntime, String> {
    if let Ok(external_url) = env::var("JTAO_UI_BACKEND") {
        let trimmed = external_url.trim().trim_end_matches('/');
        if !trimmed.is_empty() {
            return Ok(BackendRuntime {
                url: trimmed.to_string(),
                child: Mutex::new(None),
            });
        }
    }

    let binary = resolve_jtao_binary()?;
    let addr = pick_free_local_addr()?;
    let addr_str = addr.to_string();

    let mut child = Command::new(&binary)
        .args(["ui", "--no-open", "--addr", &addr_str])
        .env("PATH", augmented_path())
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|e| format!("spawn {} ui: {e}", binary.display()))?;

    let deadline = Instant::now() + Duration::from_secs(4);
    while Instant::now() < deadline {
        if TcpStream::connect_timeout(&addr, Duration::from_millis(80)).is_ok() {
            return Ok(BackendRuntime {
                url: format!("http://{addr_str}"),
                child: Mutex::new(Some(child)),
            });
        }
        if let Ok(Some(status)) = child.try_wait() {
            return Err(format!("jtao ui backend exited early with status {status}"));
        }
        thread::sleep(Duration::from_millis(40));
    }

    let _ = child.kill();
    let _ = child.wait();
    Err(format!("timed out waiting for jtao ui backend on {addr_str}"))
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let backend = start_local_backend().unwrap_or_else(|err| {
        eprintln!("[jtao-desktop] failed to start local backend: {err}");
        BackendRuntime {
            url: "http://127.0.0.1:17330".to_string(),
            child: Mutex::new(None),
        }
    });

    let app = tauri::Builder::default()
        .plugin(tauri_plugin_dialog::init())
        .manage(backend)
        .invoke_handler(tauri::generate_handler![
            get_backend_url,
            pick_scan_directory,
            copy_to_clipboard
        ])
        .build(tauri::generate_context!())
        .expect("error while building jtao desktop application");

    app.run(|app_handle, event| {
        if let RunEvent::Exit = event {
            if let Some(runtime) = app_handle.try_state::<BackendRuntime>() {
                runtime.shutdown();
            }
        }
    });
}
