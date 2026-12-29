//! Opening a file that must lie inside the media folder.

use std::fs::File;
use std::io;
use std::path::{Path, PathBuf};

/// Opens `path` and returns the file and its real path, or `None` when the
/// file that was opened lies outside `root`, which must be canonical. The
/// check reads where the open file is, not where the path pointed earlier,
/// so a link swapped in between the check and the read changes nothing:
/// read from the returned file, never from the path again.
pub fn open_inside(root: &Path, path: &Path) -> io::Result<Option<(File, PathBuf)>> {
    let file = File::open(path)?;
    let real = real_path(&file, path)?;
    Ok(real.starts_with(root).then_some((file, real)))
}

#[cfg(target_os = "linux")]
fn real_path(file: &File, _: &Path) -> io::Result<PathBuf> {
    use std::os::fd::AsRawFd;
    std::fs::read_link(format!("/proc/self/fd/{}", file.as_raw_fd()))
}

#[cfg(target_vendor = "apple")]
fn real_path(file: &File, _: &Path) -> io::Result<PathBuf> {
    use std::os::unix::ffi::OsStringExt;
    let path = rustix::fs::getpath(file)?;
    Ok(std::ffi::OsString::from_vec(path.into_bytes()).into())
}

// shortcut: no safe API gives the path of an open handle here (Windows needs
// GetFinalPathNameByHandleW, and unsafe code is forbidden), so this checks the
// path after the open and a link swapped in between is not caught; making
// links on Windows needs admin rights or developer mode. Upgrade when a safe
// wrapper is in the dependency tree.
#[cfg(not(any(target_os = "linux", target_vendor = "apple")))]
fn real_path(_: &File, path: &Path) -> io::Result<PathBuf> {
    std::fs::canonicalize(path)
}

#[cfg(test)]
mod tests {
    use super::open_inside;

    #[test]
    fn only_files_inside_the_root_open() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("media");
        std::fs::create_dir(&root).unwrap();
        std::fs::write(root.join("a.ogg"), b"a").unwrap();
        std::fs::write(dir.path().join("secret"), b"s").unwrap();
        let root = std::fs::canonicalize(&root).unwrap();

        let (_, real) = open_inside(&root, &root.join("a.ogg")).unwrap().unwrap();
        assert_eq!(real, root.join("a.ogg"));
        assert!(
            open_inside(&root, &root.join("../secret"))
                .unwrap()
                .is_none()
        );
        assert!(open_inside(&root, &root.join("missing")).is_err());

        #[cfg(unix)]
        {
            std::os::unix::fs::symlink(dir.path().join("secret"), root.join("out")).unwrap();
            std::os::unix::fs::symlink(root.join("a.ogg"), root.join("in")).unwrap();
            assert!(open_inside(&root, &root.join("out")).unwrap().is_none());
            let (_, real) = open_inside(&root, &root.join("in")).unwrap().unwrap();
            assert_eq!(real, root.join("a.ogg"));
        }
    }
}
