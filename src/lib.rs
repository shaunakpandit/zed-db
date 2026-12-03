use std::collections::HashMap;
use zed_extension_api::{self as zed, serde_json::json, settings::LspSettings, LanguageServerId, Result, Worktree};

/// Releases carry `zsql-lsp-<os>-<arch>[.exe]` and `sqls-<os>-<arch>[.exe]`,
/// built by .github/workflows/release.yml.
const RELEASES: &str = "shaunakpandit/zed-db";

#[derive(Default)]
struct Zsql {
    paths: HashMap<&'static str, String>,
}

impl Zsql {
    /// `name` from PATH, else from the latest release, kept in the extension's work dir.
    fn binary(&mut self, name: &'static str, id: &LanguageServerId, worktree: &Worktree) -> Result<String> {
        if let Some(path) = worktree.which(name) {
            return Ok(path);
        }
        if let Some(path) = self.paths.get(name) {
            return Ok(path.clone());
        }
        zed::set_language_server_installation_status(id, &zed::LanguageServerInstallationStatus::CheckingForUpdate);
        let release =
            zed::latest_github_release(RELEASES, zed::GithubReleaseOptions { require_assets: true, pre_release: false })?;
        let (os, arch) = zed::current_platform();
        let (os, ext) = match os {
            zed::Os::Mac => ("darwin", ""),
            zed::Os::Linux => ("linux", ""),
            zed::Os::Windows => ("windows", ".exe"),
        };
        let arch = match arch {
            zed::Architecture::Aarch64 => "arm64",
            zed::Architecture::X8664 => "amd64",
            zed::Architecture::X86 => return Err("32-bit x86 is not supported".into()),
        };
        let asset_name = format!("{name}-{os}-{arch}{ext}");
        let asset = release
            .assets
            .iter()
            .find(|a| a.name == asset_name)
            .ok_or_else(|| format!("release {} has no asset {asset_name}", release.version))?;
        let dir = format!("release-{}", release.version);
        let file = format!("{dir}/{asset_name}");
        if !std::fs::metadata(&file).is_ok_and(|m| m.is_file()) {
            zed::set_language_server_installation_status(id, &zed::LanguageServerInstallationStatus::Downloading);
            std::fs::create_dir_all(&dir).map_err(|e| e.to_string())?;
            zed::download_file(&asset.download_url, &file, zed::DownloadedFileType::Uncompressed)?;
            zed::make_file_executable(&file)?;
            for entry in std::fs::read_dir(".").into_iter().flatten().flatten() {
                let entry_name = entry.file_name();
                let entry_name = entry_name.to_string_lossy();
                if entry_name.starts_with("release-") && entry_name != dir {
                    std::fs::remove_dir_all(entry.path()).ok();
                }
            }
        }
        // zsql-lsp gets the sqls path as an argument, so it must be absolute.
        let path = std::env::current_dir().map_err(|e| e.to_string())?.join(file).to_string_lossy().into_owned();
        self.paths.insert(name, path.clone());
        Ok(path)
    }
}

impl zed::Extension for Zsql {
    fn new() -> Self {
        Zsql::default()
    }

    // Zed bypasses this when `lsp.zsql.binary.path` is set in settings.
    fn language_server_command(&mut self, id: &LanguageServerId, worktree: &Worktree) -> Result<zed::Command> {
        Ok(zed::Command {
            command: self.binary("zsql-lsp", id, worktree)?,
            args: vec!["-sqls".into(), self.binary("sqls", id, worktree)?],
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
