use zed_extension_api::{self as zed, serde_json::json, settings::LspSettings, LanguageServerId, Result, Worktree};

const PROXY: &str = "zsql-lsp";

struct Zsql {
    sqls_path: Option<String>,
}

impl Zsql {
    /// sqls from PATH, else the latest GitHub release, kept in the extension's work dir.
    fn sqls_path(&mut self, id: &LanguageServerId, worktree: &Worktree) -> Result<String> {
        if let Some(path) = worktree.which("sqls") {
            return Ok(path);
        }
        if let Some(path) = &self.sqls_path {
            return Ok(path.clone());
        }
        zed::set_language_server_installation_status(id, &zed::LanguageServerInstallationStatus::CheckingForUpdate);
        let release = zed::latest_github_release(
            "sqls-server/sqls",
            zed::GithubReleaseOptions { require_assets: true, pre_release: false },
        )?;
        let (os, _) = zed::current_platform();
        let (os, exe) = match os {
            zed::Os::Mac => ("darwin", "sqls"),
            zed::Os::Linux => ("linux", "sqls"),
            zed::Os::Windows => ("windows", "sqls.exe"),
        };
        let prefix = format!("sqls-{os}-");
        let asset = release
            .assets
            .iter()
            .find(|a| a.name.starts_with(&prefix))
            .ok_or_else(|| format!("no sqls release asset starting with {prefix}"))?;
        let dir = format!("sqls-{}", release.version);
        let binary = format!("{dir}/{exe}");
        if !std::fs::metadata(&binary).is_ok_and(|m| m.is_file()) {
            zed::set_language_server_installation_status(id, &zed::LanguageServerInstallationStatus::Downloading);
            zed::download_file(&asset.download_url, &dir, zed::DownloadedFileType::Zip)?;
            zed::make_file_executable(&binary)?;
            for entry in std::fs::read_dir(".").into_iter().flatten().flatten() {
                let name = entry.file_name();
                let name = name.to_string_lossy();
                if name.starts_with("sqls-") && name != dir {
                    std::fs::remove_dir_all(entry.path()).ok();
                }
            }
        }
        // zsql-lsp runs from elsewhere, so it needs an absolute path.
        let path = std::env::current_dir()
            .map_err(|e| e.to_string())?
            .join(binary)
            .to_string_lossy()
            .into_owned();
        self.sqls_path = Some(path.clone());
        Ok(path)
    }
}

impl zed::Extension for Zsql {
    fn new() -> Self {
        Zsql { sqls_path: None }
    }

    // Zed bypasses this when `lsp.zsql.binary.path` is set in settings.
    fn language_server_command(&mut self, id: &LanguageServerId, worktree: &Worktree) -> Result<zed::Command> {
        let proxy = worktree.which(PROXY).ok_or_else(|| {
            format!("{PROXY} not found on PATH: go install github.com/shaunakpandit/zed-db/{PROXY}@latest")
        })?;
        Ok(zed::Command {
            command: proxy,
            args: vec!["-sqls".into(), self.sqls_path(id, worktree)?],
            env: worktree.shell_env(),
        })
    }

    /// `lsp.zsql.settings` in Zed settings is sqls' config (connections, ...).
    /// Without it, sqls reads ~/.config/sqls/config.yml.
    fn language_server_workspace_configuration(
        &mut self,
        id: &LanguageServerId,
        worktree: &Worktree,
    ) -> Result<Option<zed::serde_json::Value>> {
        let settings = LspSettings::for_worktree(id.as_ref(), worktree)?.settings;
        Ok(settings.map(|s| json!({ "sqls": s })))
    }
}

zed::register_extension!(Zsql);
