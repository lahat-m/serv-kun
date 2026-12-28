package scaffold

import (
	"fmt"
	"regexp"
	"strings"
)

// SSHAccessWorkflowPath is where the recovery workflow lives in a repository.
const SSHAccessWorkflowPath = ".github/workflows/ssh-access.yml"

// sshAccessWorkflow lets a new machine back into the server with no console:
// it reaches the server with the deploy key this repository already holds and
// runs `serv-kun ssh keys add` there. A lost workstation then costs a click in
// the Actions tab instead of a session in the provider's web console.
//
// Inputs go through env, never into the script text: ${{ inputs.x }} pasted
// into a run: block is shell injection for anyone who can start the workflow.
//
// __NAME__ is the server's name, which names the key file on the new machine
// (~/.ssh/<name>) and its ~/.ssh/config alias. It is substituted by
// SSHAccessWorkflowFor rather than text/template, whose {{ }} would collide
// with the workflow's own ${{ }} expressions.
const sshAccessWorkflow = `name: Grant SSH access

# Lets a new machine log in to the server, without the provider's web console.
# Run it by hand: Actions > Grant SSH access > Run workflow.
#
# MANUAL, before running it:
#   1. On the new machine:  ssh-keygen -t ed25519 -f ~/.ssh/__NAME__ -C "__NAME__ <machine name>"
#   2. Either add ~/.ssh/__NAME__.pub to your GitHub account (Settings >
#      SSH and GPG keys) and give your GitHub username below, or paste the
#      .pub file's single line as public_key. Never ~/.ssh/__NAME__ itself:
#      that is the private key.
#
# It connects with the same secrets as the deploy workflow, so it only works
# while that deploy key is still authorized on the server. With serv-kun 1.5.6
# or later there (and the sudo rule from 'serv-kun ci') it can add keys for
# any account; with an older one, only for the account it logs in as.
#
# Anyone who can run workflows in this repository (write access) can add a
# key with this. They could already change what the deploy runs on the
# server, so it widens little, but it is worth knowing.
#
# MANUAL, afterwards: add the alias the job prints to ~/.ssh/config on the
# new machine, log in with 'ssh __NAME__', then remove the lost machine's key
# with 'sudo serv-kun ssh keys remove'. It shows when each key
# last logged in, which is how to tell the lost one from this deploy key.

on:
  workflow_dispatch:
    inputs:
      github_user:
        description: "GitHub username whose public keys (github.com/<name>.keys) to add"
        required: false
      public_key:
        description: "Or the one line in ~/.ssh/__NAME__.pub"
        required: false
      server_user:
        description: "Server account to add them to (empty: the deploy user)"
        required: false

permissions:
  contents: read

jobs:
  grant:
    runs-on: ubuntu-latest
    steps:
      - name: Check the inputs and secrets
        env:
          HETZNER_HOST: ${{ secrets.HETZNER_HOST }}
          HETZNER_SSH_USER: ${{ secrets.HETZNER_SSH_USER }}
          HETZNER_SSH_KEY: ${{ secrets.HETZNER_SSH_KEY }}
          GH_USER: ${{ inputs.github_user }}
          PUB_KEY: ${{ inputs.public_key }}
          SERVER_USER: ${{ inputs.server_user }}
        run: |
          missing=
          for name in HETZNER_HOST HETZNER_SSH_USER HETZNER_SSH_KEY; do
            [ -n "${!name}" ] || missing="$missing $name"
          done
          if [ -n "$missing" ]; then
            echo "::error::Secrets not set:$missing — the same ones the deploy workflow uses."
            exit 1
          fi
          if [ -z "$GH_USER" ] && [ -z "$PUB_KEY" ]; then
            echo "::error::Both github_user and public_key were empty. Run the workflow again (Run workflow, not Re-run) and paste the line from ~/.ssh/__NAME__.pub into public_key."
            exit 1
          fi
          if [ -n "$GH_USER" ] && ! printf '%s' "$GH_USER" | grep -Eq '^[A-Za-z0-9](-?[A-Za-z0-9]){0,38}$'; then
            echo "::error::github_user is not a GitHub username."
            exit 1
          fi
          case "$PUB_KEY" in
            *PRIVATE*) echo "::error::That is a private key. Paste the .pub file instead, and treat that private key as exposed."; exit 1 ;;
          esac
          if [ -n "$PUB_KEY" ] && ! printf '%s' "$PUB_KEY" | grep -Eq '^[A-Za-z0-9@._+/=:, -]+$'; then
            echo "::error::public_key has characters an SSH public key line doesn't."
            exit 1
          fi
          if [ -n "$SERVER_USER" ] && ! printf '%s' "$SERVER_USER" | grep -Eq '^[a-z_][a-z0-9_-]{0,31}$'; then
            echo "::error::server_user is not a Linux username."
            exit 1
          fi

      - name: Add the keys on the server
        uses: appleboy/ssh-action@v1.2.0
        env:
          GH_USER: ${{ inputs.github_user }}
          PUB_KEY: ${{ inputs.public_key }}
          SERVER_USER: ${{ inputs.server_user }}
        with:
          host: ${{ secrets.HETZNER_HOST }}
          username: ${{ secrets.HETZNER_SSH_USER }}
          key: ${{ secrets.HETZNER_SSH_KEY }}
          envs: GH_USER,PUB_KEY,SERVER_USER
          script: |
            set -e
            me=$(id -un)
            target="${SERVER_USER:-$me}"

            # Older serv-kun answers 'ssh keys --help' with the ssh help and
            # exit 0, so ask for something only 1.5.6 and later print.
            if sudo -n serv-kun ssh keys add --help 2>/dev/null | grep -q -- '--github'; then
              set -- --user "$target"
              [ -z "$GH_USER" ] || set -- "$@" --github "$GH_USER"
              [ -z "$PUB_KEY" ] || set -- "$@" --key "$PUB_KEY"
              exec sudo -n serv-kun ssh keys add --name __NAME__ "$@"
            fi

            # serv-kun here predates 'ssh keys' (1.5.6), or this account can't
            # run it with sudo. This account can still add to its own
            # authorized_keys: no sudo needed, every key checked by ssh-keygen.
            if [ "$target" != "$me" ]; then
              echo "serv-kun on this server predates 'ssh keys', so keys can only be added for $me,"
              echo "the account this workflow logs in as. Run it again with server_user empty."
              exit 1
            fi
            echo "serv-kun on this server predates 'ssh keys' — adding to $me's own authorized_keys."
            umask 077
            new=$(mktemp)
            if [ -n "$GH_USER" ]; then
              # Not piped straight into awk: a pipeline's status is awk's, and a
              # failed fetch would read as "no usable key".
              if ! gh_keys=$(curl -fsSL "https://github.com/$GH_USER.keys"); then
                echo "Could not fetch github.com/$GH_USER.keys — is the username right, and does this server reach GitHub?"
                rm -f "$new"
                exit 1
              fi
              printf '%s\n' "$gh_keys" | awk -v c="github.com/$GH_USER" 'NF == 2 { $0 = $0 " " c } NF { print }' > "$new"
            fi
            [ -z "$PUB_KEY" ] || printf '%s\n' "$PUB_KEY" >> "$new"
            mkdir -p ~/.ssh
            touch ~/.ssh/authorized_keys
            added=0
            present=0
            while IFS= read -r line; do
              fp=$(printf '%s\n' "$line" | ssh-keygen -lf - 2>/dev/null | awk '{ print $2 }')
              if [ -z "$fp" ]; then
                echo "skipped, not a public key: $(printf '%s' "$line" | cut -c1-30)..."
              elif ssh-keygen -lf ~/.ssh/authorized_keys 2>/dev/null | awk '{ print $2 }' | grep -qxF "$fp"; then
                echo "already there: $fp"
                present=$((present + 1))
              else
                printf '%s\n' "$line" >> ~/.ssh/authorized_keys
                echo "added: $fp"
                added=$((added + 1))
              fi
            done < "$new"
            rm -f "$new"
            chmod 700 ~/.ssh
            chmod 600 ~/.ssh/authorized_keys
            if [ "$added" -eq 0 ] && [ "$present" -eq 0 ]; then
              echo "No usable public key in the input — nothing added."
              exit 1
            fi
            echo
            echo "MANUAL, on the new machine — add to ~/.ssh/config, with this server's IP:"
            echo "    Host __NAME__"
            echo "        HostName <server IP>"
            echo "        User $me"
            echo "        IdentityFile ~/.ssh/__NAME__"
            echo "        IdentitiesOnly yes"
            echo "then: ssh __NAME__"
            echo
            echo "MANUAL, once logged in — update serv-kun, which needs full sudo:"
            echo "  if you know $me's password:"
            echo "    curl -fsSL https://raw.githubusercontent.com/lahat-m/serv-kun/main/install.sh | sudo bash"
            echo "  if not, make an account of your own first (it asks for a password and your public key),"
            echo "  log in as it, and run the line above there:"
            echo "    sudo serv-kun user"
`

var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// CheckServerName validates a name used for a key file and an ssh alias.
func CheckServerName(name string) error {
	if !serverName.MatchString(name) {
		return fmt.Errorf("%q can't name a key file and ssh alias — use letters, digits, '.', '_' or '-', e.g. kuniel", name)
	}
	return nil
}

// SSHAccessWorkflowFor renders the workflow for the server called name.
func SSHAccessWorkflowFor(name string) (string, error) {
	if err := CheckServerName(name); err != nil {
		return "", err
	}
	return strings.ReplaceAll(sshAccessWorkflow, "__NAME__", name), nil
}
