# Coves releases

Deploy a verified commit whenever it is ready. Cut a release when you have a
milestone worth recommending to self-hosters or a fix they should install.
There is no shared calendar or coordinated version bump.

The AppView, web client and Tidepool each own their annotated Git tags and
changelog. An example: a new moderation tool might take the AppView from
`v0.9.3` to `v0.10.0`. A web fix might take web from `v0.6.1` to `v0.6.2`.
Tidepool can stay where it is. Mobile keeps its store versions and Fastlane flow.

## Pick a milestone

- Before 1.0, increase the minor number for features or incompatible changes.
  Reset the patch number to zero. Flag any breaking change prominently.
- Increase the patch number for compatible fixes, including security updates.
- Choose 1.0 when the project commits to a supported interface and upgrade
  path. After that, use major versions for incompatible changes.

Clients should check capabilities and handle unsupported operations. A tag
doesn't tell you which lexicons a server implements or which features are on.
When a change spans repositories, document the rollout order and what older
clients will see. Roll out compatible readers before writers.

## Identify a build

Check the running container on the host. Use `coves-prod-appview`,
`coves-prod-frontend` or `tidepool-prod` and a full checkout of that repository
with its tags fetched. The lookup uses only annotated `vMAJOR.MINOR.PATCH`
tags, just like the release commands. It ignores prereleases and lightweight tags.

```sh
container=coves-prod-appview
docker inspect -f '{{.State.Status}} {{.Config.Image}} {{.Image}}' "$container"
revision=$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$container")
bash scripts/release.sh describe "$revision"
```

`v0.10.0-7-gabc1234` means seven commits beyond a milestone. Before the
first tag, the script prints the short commit ID. Older images may have no
revision label. In that case, look up the short SHA in the AppView or web
image tag. Tidepool's `prod` alias alone cannot identify an old revision.
Keep the image ID too: rebuilding the same commit can produce different bytes.

## Publish deliberately

Follow the repository's [release guide](../RELEASING.md). Review the notes
and verify the tagged commit before pushing that one tag. Never move a
published tag. Issue a new patch for corrections. Check `git remote get-url
--push --all origin` first: one push can publish to multiple destinations.
Publishing an image or a [release.software](https://release.software/)
record is separate from tagging a commit.
