# APK Builder

**A local build machine for Android apps — in one Windows program.**

APK Builder watches your GitHub repositories, builds new commits on your own
PC, signs the APKs with your keystore, and publishes the GitHub release.
No cloud build minutes, no uploading your signing keys anywhere, no
hand-written CI pipelines. Push a commit; an APK comes out.

It builds real projects — Flutter, Gradle (Kotlin/Java), and Go — from a
GitHub repo, a folder on disk, or a dropped source .zip.

![APK Builder demo](docs/demo.gif)

## Download

From the [releases page](https://github.com/Tr33oflife/apk-builder-releases/releases):

- **Installer** (`ApkBuilder-Setup-*.exe`) — per-user install, no admin
  rights, Start Menu entry, clean uninstall.
- **Portable ZIP** (`apk-builder-*-windows.zip`) — unzip anywhere and run.
  Nothing is installed; your settings live in `%APPDATA%\ApkBuilder`.

Windows 10/11, 64-bit. The program is unsigned (see the FAQ for what that
means and why), so Windows Defender may flag it on first run — the
workaround is documented there too.

## First build in about five minutes

1. Launch APK Builder. The Home screen walks you through it: connect
   GitHub (device sign-in, no token to paste), and let the toolchain
   check confirm Git, a JDK, the Android SDK, and Flutter if you use it.
2. **Or skip straight to proof:** press **Build the demo app**. A tiny
   project is cloned, built, and signed in about two minutes.
3. Add your own project — a GitHub repo, a folder, or a source .zip —
   and build. Turn on a **watch** and every new commit builds itself.

## What it does

- **Watches** — poll a repo branch; new commits build automatically and
  can publish themselves.
- **Builds locally** — Flutter, Gradle, and Go routes, with per-project
  SDK selection, ABI splits, Dart defines, and chained Windows builds.
- **Signs on your machine** — keystores never leave the PC. Passwords,
  when you choose to save them, live in the Windows Credential Manager.
- **Publishes** — creates the GitHub release, uploads the APKs, uses your
  `RELEASE_NOTES.md` as the release body.
- **Remote queue** — post build jobs to a small Cloudflare Worker and
  this PC claims and builds them.
- **Crash recovery** — if the app or the PC dies mid-build, the next
  launch says so plainly and offers a retry. Nothing is left in a
  mystery state.
- **Disk discipline** — per-project retention keeps your build folders
  from eating the drive; a low disk warns you *before* the build, not
  during it.
- **Honest failures** — when a build fails, you get one plain-English
  sentence about what failed and what to try, above the full log.

## Privacy

**No telemetry.** APK Builder sends nothing anywhere except the services
you configure yourself: GitHub (your repos and releases), and — only if
you set them up — your own notification webhook, ntfy topic, build
queue, and results relay. Your keystores, passwords, and project files
stay on your PC.

## Support

Latest release only — see [SUPPORT.md](SUPPORT.md). Before filing an
issue, the **Download diagnostics (.zip)** button in the app gives you a
bundle (logs + redacted settings) that makes bug reports fixable.

## Building from source

```
go build -trimpath -ldflags "-s -w -H windowsgui" .
```

Go 1.24+. The UI is embedded vanilla HTML/CSS/JS in `ui/` — no build
step. Tests: `go test .`

## License

MIT — see [LICENSE](LICENSE).
