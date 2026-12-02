# Releasing

Versions follow semver; 0.x releases may still change the API.

1. **Changelog.** On `main`, add a `## X.Y.Z` section at the top of `CHANGELOG.md`: what changed for people running BrowserPier and for agents. CI uses this section as the release notes.
2. **Browser definition.** If anything about how browser containers are started changed since the last release (flags, environment, mounts, entrypoint behaviour), bump `docker.Spec` in `internal/docker/docker.go`, so an update stops the old browsers instead of picking them up. Say so in the changelog's **Before you update** line, and say to restart any browser still running on the old image. The release with the file chooser portal (PROJ-152, PROJ-181; definition 7) must say it: a browser left on the old image keeps Chromium's GTK file dialog, which can hand a page any file in the container (PROJ-183), until it restarts.
3. **Check the files.** `deploy/release-files.sh X.Y.Z /tmp/dist` must succeed: it pins the install files and pulls the notes out of the changelog.
4. **Tag:** `git tag -a vX.Y.Z -m "BrowserPier X.Y.Z" && git push origin vX.Y.Z` (make sure the tagged commit's message does not contain `[skip ci]`, or GitHub Actions skips the tag push too). CI then:
   - runs the tests
   - publishes `ghcr.io/oni-giri/browser-pier` and `ghcr.io/oni-giri/browser-pier-chromium` as `X.Y.Z`, `X.Y` and `latest`, for amd64 and arm64
   - makes the GitHub release, with `docker-compose.yml`, `Caddyfile` and `env.example` pinned to `X.Y.Z`
5. **Check:**
   - the release page has its three files
   - both images pull without signing in: `docker pull ghcr.io/oni-giri/browser-pier:X.Y.Z` and `docker pull ghcr.io/oni-giri/browser-pier-chromium:X.Y.Z`
   - `docker run --rm ghcr.io/oni-giri/browser-pier:X.Y.Z -version` prints `vX.Y.Z`
6. **Umbrel.** In `umbrel/yakitori-browserpier/`:
   - **Pin the image:** in `docker-compose.yml`, set it to `ghcr.io/oni-giri/browser-pier:X.Y.Z@sha256:<digest>`. The digest is the multi-arch index's, from `docker buildx imagetools inspect ghcr.io/oni-giri/browser-pier:X.Y.Z`.
   - **Pin the browser image:** set `BROWSERPIER_BROWSER_IMAGE` the same way, with `browser-pier-chromium`'s digest.
   - **Version:** set `version:` in `umbrel-app.yml` to `X.Y.Z`, fill in `releaseNotes`, and check `description:` for any architecture notes (remove single-arch caveats on multi-arch releases; add one for single-arch fallback builds).
   - **Publish:** commit to `main`, then copy the folder into the app store repository, `Oni-giri/yakitoris-app-store`.

## When CI is unavailable (manual fallback)

If `ci.yml` is disabled or GitHub Actions is unavailable, release from a trusted build host (the procedure used for 0.5.0 and 0.6.0):

1. **Test and tag.** Run `go vet ./...`, `make test`, and the Docker checks against the release browser image (at minimum `TestLoginSurvivesStopAndStart` and `TestImageHasEnoughSpareKeys`). Tag `vX.Y.Z` on `main` and push the tag (`git tag -a vX.Y.Z -m "BrowserPier X.Y.Z" && git push origin vX.Y.Z`).
2. **Build and push both images with OCI labels** from the tagged commit (`rev=$(git rev-parse "v$v^{commit}")`, `created=$(date -u +%Y-%m-%dT%H:%M:%SZ)`), signed in to `ghcr.io`:
   ```sh
   v=X.Y.Z
   minor=${v%.*}
   rev=$(git rev-parse "v$v^{commit}")
   created=$(date -u +%Y-%m-%dT%H:%M:%SZ)
   set -- \
     --label "org.opencontainers.image.source=https://github.com/Oni-giri/browser-pier" \
     --label "org.opencontainers.image.version=v$v" \
     --label "org.opencontainers.image.revision=$rev" \
     --label "org.opencontainers.image.created=$created" \
     --label "org.opencontainers.image.licenses=Apache-2.0"

   docker build "$@" --build-arg "VERSION=v$v" \
     -t "ghcr.io/oni-giri/browser-pier:$v" \
     -t "ghcr.io/oni-giri/browser-pier:$minor" .
   docker build "$@" -f images/chromium/Dockerfile \
     -t "ghcr.io/oni-giri/browser-pier-chromium:$v" \
     -t "ghcr.io/oni-giri/browser-pier-chromium:$minor" .

   docker push "ghcr.io/oni-giri/browser-pier:$v"
   docker push "ghcr.io/oni-giri/browser-pier:$minor"
   docker push "ghcr.io/oni-giri/browser-pier-chromium:$v"
   docker push "ghcr.io/oni-giri/browser-pier-chromium:$minor"
   ```
   - **Leave `latest` alone** when building for one architecture (for example `amd64` only): moving `latest` to a single-arch manifest breaks `arm64` installs tracking `latest`. Note the architecture limit in `CHANGELOG.md`'s **Before you update** section, and restore multi-arch images (and move `latest`) on the next CI release.
   - If the host can build multi-arch (`docker buildx build --platform linux/amd64,linux/arm64 --push`), tag `latest` too.
3. **Prepare the release files and append image digests to the notes:**
   ```sh
   deploy/release-files.sh "$v" dist
   { echo; echo "**Images**, to pin as the Umbrel app does:"; echo; } >>dist/notes.md
   for image in browser-pier browser-pier-chromium; do
     ref="ghcr.io/oni-giri/$image:$v"
     digest=$(docker buildx imagetools inspect --format '{{json .Manifest.Digest}}' "$ref" | tr -d '"')
     echo "- \`$ref@$digest\`" >>dist/notes.md
   done
   ```
   (If single-arch, note `(amd64 only)` in the heading, as in v0.5.0 and v0.6.0.)
4. **Create the GitHub release:**
   ```sh
   gh release create "v$v" --verify-tag --title "BrowserPier v$v" \
     --notes-file dist/notes.md \
     dist/docker-compose.yml dist/Caddyfile dist/env.example
   ```
   Then run steps 5 (Check) and 6 (Umbrel) above.
