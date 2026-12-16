Put `update-pubkey.pem` here (the PUBLIC half of the release signing key, from
`tools/gen-signing-key.sh`). It is installed as /etc/violoop/update-pubkey.pem and
used to verify device updates. The os-image GitHub workflow writes it for you from
the RELEASE_SIGNING_KEY secret. `os/build.sh` also drops the runtime bundle here.
