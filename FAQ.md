# FAQ

## Windows says the program might be dangerous / Defender removed it

APK Builder is unsigned. Code-signing certificates that Windows trusts
cost a yearly subscription the project doesn't buy, so releases ship
without one. Two consequences:

- **SmartScreen** may warn on first run. Choose *More info → Run anyway*.
- **Windows Defender** occasionally quarantines unsigned Go binaries on
  a machine-learning heuristic. If that happens, restore the file from
  *Protection history* and add the folder you installed APK Builder
  into to Defender's exclusion list.

Every release prints the SHA-256 checksums of its downloads on the
release page, and the in-app updater verifies the checksum before it
installs anything.

## My GitHub login stopped working

The GitHub sign-in token lives about eight hours; the app refreshes it
in the background. If a build suddenly fails with a 401 or "token
expired" message, use **Disconnect GitHub** in the sidebar and connect
again — that clears the dead token and signs you in fresh.

## Which Flutter version does it use?

Per project. A profile can name the Flutter SDK it builds with, so a
project pinned to one Flutter release never has to fight another
project's. The Settings screen holds the default paths; a profile can
override them.

## Where do my files live?

- Settings, profiles, and history: `%APPDATA%\ApkBuilder`
- Build work folders and outputs: the storage folder you pick in
  Settings (per project, under it)
- Signing passwords (only if you choose to save them): the Windows
  Credential Manager — never a file, never the settings JSON.

## The build folder is huge. What eats the space?

Work trees and old build outputs. APK Builder keeps the newest 10
builds' artifacts per project by default and prunes the rest
automatically (Settings → *Finished builds to keep per project*). The
**Clean up** screen shows per-project sizes and prunes on demand.

## Does it phone home?

No. See the Privacy section of the README. Update checks fetch a small
version file from the project's own GitHub releases — that is the only
traffic the app generates on its own, and it can be ignored simply by
never applying an update.

## Can it build iOS apps?

No. It builds Android APKs (and Windows bundles from Flutter projects).
iOS builds require a Mac and Xcode signing; that's out of scope by
design.
