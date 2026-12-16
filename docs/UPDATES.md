# Releases and updates

One ECDSA P-256 key signs everything. The private key is only in the GitHub secret
`RELEASE_SIGNING_KEY`. The public key is derived from that secret in CI and embedded in the
Windows exe and the device image (`/etc/violoop/update-pubkey.pem`).

```bash
tools/gen-signing-key.sh ~/violoop-keys
```

Then add the secret: GitHub repo → Settings → Secrets and variables → Actions → New
repository secret → `RELEASE_SIGNING_KEY` = the contents of `release-signing.key.pem`.

> Rotating the key means shipping one last release signed with the *old* key that contains the
> *new* public key: a device `os-overlay` update of `/etc/violoop/update-pubkey.pem`, and a
> Windows build with the new key embedded. Then switch the secret.

## Windows app

```bash
git tag -a win-v1.2.0 -m "Notch opens faster; mic stops on silence"
```

```bash
git push origin win-v1.2.0
```

`windows-release.yml` runs the tests and publishes `VioloopNotch-1.2.0-win-x64.exe` with the
key embedded. It writes and signs `SHA256SUMS` and creates the release. The annotated tag
message becomes the release notes the notch shows. A tag with a suffix (`win-v1.3.0-beta1`)
is published as a prerelease, which apps only take if `IncludePrereleases` is on.

## Device runtime (and OS files)

```bash
git tag -a device-v1.2.0 -m "Better recall ranking"
```

```bash
git push origin device-v1.2.0
```

`device-release.yml` builds llama-server and whisper-server for aarch64 in Debian 12. It
downloads the aarch64 wheels, packages `violoop-device-1.2.0.tar.gz`, then signs and publishes it.
The bundle contains:

```
VERSION  manifest.json  install.sh  native-build.sh  requirements.txt
src/violoop/  ui/  wheels/  native/bin/  os-overlay/   [apt-packages.txt]
```

**On the device** (`violoop/updater.py`, every 6 h and from Settings → CHECK) the update runs
in two halves.

As user `violoop`, the updater:
1. Lists releases, picks the newest `device-v*` newer than `/opt/violoop/current/VERSION`.
2. Downloads into `/var/lib/violoop/updates/<ver>/`. When offline, it records the state and retries later.
3. Verifies the signature over `SHA256SUMS`, then the SHA-256 of the tarball.
4. Extracts safely into `/opt/violoop/releases/<ver>`, rejecting absolute paths, `..`, links out
   of the tree and device nodes, and checks that `VERSION` matches the tag.
5. When you press INSTALL, or run `sudo violoop-update install` (wrapper in /usr/local/sbin; also `check` and `verify`), it starts
   `violoop-update-apply@<ver>`. sudoers allows exactly that one command.

As root, `violoop-update-apply`:
1. Runs the release's `install.sh`, which builds its venv from the bundled wheels with no network.
2. Snapshots the root if it is btrfs. It copies `os-overlay/` over `/`, backing up every file
   it replaces and listing every file it adds, then checks the sudoers file.
3. Switches `/opt/violoop/current` atomically (`ln -sfn` + `mv -T`).
4. Restarts the services and waits up to 3 min for `/api/health` to report the new version.
5. **On any failure it rolls back**: restores the backed-up OS files, removes the added ones,
   switches the symlink back and restarts. The outcome goes to `/var/lib/violoop/update-result.json`,
   which the Settings screen shows.

Only the current and previous releases are kept on disk. You can roll back by hand at any time:

```bash
sudo ln -sfn /opt/violoop/releases/<old> /opt/violoop/current && sudo systemctl restart violoopd violoop-llm violoop-stt violoop-kiosk
```

**Kernel and base OS** packages come from Armbian/Debian through `apt`. For a whole new base
image, build one with `os-image.yml` and reflash. Chats and models live in
`/var/lib/violoop` and can be copied across with `rsync`.

## Splitting into separate repos

If the device runtime moves to its own repo, set `update.repo = "owner/violoop-device"` in
`/etc/violoop/violoop.toml` (ship that change in a last bundle from the old repo). For the
Windows app, build with `-p:UpdateRepo=owner/violoop-windows`. The workflow passes
`${{ github.repository }}` automatically.
