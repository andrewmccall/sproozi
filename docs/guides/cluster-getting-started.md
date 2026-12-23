# Get started on a cluster

Run your coding agent in Kubernetes so you can close your laptop while it
works. This guide has three parts, each about ten minutes:

1. [Get up and running](#1-get-up-and-running): install Sproozi, start Codex in
   the cluster, disconnect and reconnect.
2. [Add an MCP server](#2-add-an-mcp-server): give the agent one new tool, and
   see the gateway allow one call and refuse another.
3. [Move a session](#3-move-a-session): start on your laptop, move to the
   cluster, and come back.

It uses a Kind cluster on your computer, so you can throw everything away
afterwards. To keep working with your laptop closed you need a cluster that runs
somewhere else: the steps are the same, without the Kind step.

You need:

- Docker, [Kind](https://kind.sigs.k8s.io/), kubectl 1.31 or later, Git, jq and
  OpenSSL. Give Docker at least 8 GB of memory.
- An OpenAI API key. The agent never sees it.
- The Sproozi CLI: `brew install andrewmccall/tap/sproozi`, or
  [another way](install.md).

Sproozi is a preview. Use an evaluation cluster, and read
[security hardening](../reference/security-hardening.md) before a longer-lived
one.

## 1. Get up and running

Three things run in the cluster:

| Part | What it does |
| --- | --- |
| Gateway | Holds your API key and checks every request an agent sends out. |
| Controller | Starts a locked-down Pod, the sandbox, for each session. |
| [Cluster executor](../../GLOSSARY.md#cluster-executor) | Owns the sessions you start in the cluster and saves their work. Your CLI talks to it. |

### Install Sproozi

Work in a new directory, and download the release that matches your CLI:

```sh
mkdir ~/sproozi-start && cd ~/sproozi-start
VERSION=$(sproozi version --json | jq -r '.version | ltrimstr("v")')
curl -fsSLO "https://github.com/andrewmccall/sproozi/releases/download/v$VERSION/sproozi_${VERSION}_kubernetes.tar.gz"
curl -fsSLO "https://github.com/andrewmccall/sproozi/releases/download/v$VERSION/checksums.txt"
grep "sproozi_${VERSION}_kubernetes.tar.gz" checksums.txt | shasum -a 256 -c -
tar -xzf "sproozi_${VERSION}_kubernetes.tar.gz"
git clone --depth 1 --branch "v$VERSION" https://github.com/andrewmccall/sproozi.git
```

Create the cluster. Calico enforces the network rules that keep an agent from
going around the gateway:

```sh
kind create cluster --name sproozi --config sproozi-release/kind/cluster.yaml
kubectl apply -f https://raw.githubusercontent.com/projectcalico/calico/v3.30.4/manifests/calico.yaml
kubectl rollout status -n kube-system daemonset/calico-node --timeout=300s
```

On your own cluster, skip that block and check that `kubectl config
current-context` names the right one. Its network plugin must
[enforce NetworkPolicy](install-kubernetes.md#before-you-start).

Install the controller and gateway:

```sh
kubectl apply --server-side --field-manager=sproozi-installer -f sproozi-release/crds.yaml
kubectl wait --for=condition=Established --timeout=60s -f sproozi-release/crds.yaml
kubectl apply --server-side --field-manager=sproozi-installer -k sproozi-release/quickstart-self-managed-ca
kubectl rollout status -n sproozi-system deployment/sproozi-certificates --timeout=180s
kubectl rollout status -n sproozi-system deployment/sproozi-gateway --timeout=180s
kubectl rollout status -n sproozi-system deployment/sproozi-controller-manager --timeout=180s
```

[Install on Kubernetes](install-kubernetes.md) explains what this creates and
which permissions it grants.

### Give the gateway your API key

The key goes to the gateway only. Run this line by itself, then paste the key
and press Enter. Nothing shows as you paste:

```sh
read -rs OPENAI_KEY
```

Store it for the gateway:

```sh
printf %s "$OPENAI_KEY" | kubectl -n sproozi-system create secret generic model-gateway-credentials \
  --from-file=openai-api-key=/dev/stdin
unset OPENAI_KEY
```

Then turn on model access, and let the gateway's certificate cover OpenAI so it
can inspect those requests:

```sh
kubectl -n sproozi-system patch deployment sproozi-certificates --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--dns=api.openai.com"}]'
kubectl -n sproozi-system rollout status deployment/sproozi-certificates --timeout=180s
kubectl -n sproozi-system set env deployment/sproozi-gateway \
  SPROOZI_ENABLED_CAPABILITIES=kubernetes.read,model.inference
kubectl -n sproozi-system rollout status deployment/sproozi-gateway --timeout=180s
```

### Start the cluster executor

Apply the executor and the settings for its sessions, using the agent image that
belongs to your CLI:

```sh
IMAGE=$(sproozi version --json | jq -r .nativeImage)
cat sproozi/examples/portable-workflows/kubernetes/owner.yaml sproozi/examples/cluster-sessions/runtime.yaml |
  sed "s|docker.io/sproozi-session/native:REPLACE_WITH_REVIEWED_DIGEST|$IMAGE|" |
  kubectl apply --server-side -f -
```

Download the agent image to the node now. It is over 1 GB, so otherwise your first
session waits for it before it starts:

```sh
kubectl run sproozi-image --image="$IMAGE" --restart=Never --command -- true
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/sproozi-image --timeout=30m
kubectl delete pod sproozi-image
```

The executor needs a certificate, so your CLI knows it is talking to the right
one, and its configuration:

```sh
umask 077
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -subj '/CN=Sproozi cluster executor' \
  -addext 'subjectAltName=DNS:sproozi-work.sproozi-sessions.svc' -keyout executor.key -out executor.crt
openssl rand -hex 32 > work-token
kubectl -n sproozi-sessions create secret generic sproozi-work-credentials \
  --from-file=tls.crt=executor.crt --from-file=tls.key=executor.key --from-file=work-token=work-token
rm executor.key work-token

{ kubectl -n sproozi-sessions create configmap sproozi-remote-executor \
    --from-file=ca.crt=executor.crt --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -

cp sproozi/examples/cluster-sessions/profile.json profile.json
{ kubectl -n sproozi-sessions create configmap sproozi-work-profile \
    --from-file=profile.json=profile.json --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -
kubectl -n sproozi-sessions rollout status deployment/sproozi-work --timeout=300s
```

### Connect your CLI

Your CLI reaches the executor through a kubeconfig context named `sproozi`. It
signs in as an account that can use the executor and nothing else in the cluster:

```sh
kubectl apply -k sproozi-release/cli-access
kubectl -n sproozi-sessions wait --for=jsonpath='{.data.token}' secret/sproozi-cli-token
TOKEN=$(kubectl -n sproozi-sessions get secret sproozi-cli-token -o jsonpath='{.data.token}' | base64 -d)
CLUSTER=$(kubectl config view --minify -o jsonpath='{.clusters[0].name}')
kubectl config set-credentials sproozi-cli --token="$TOKEN"
kubectl config set-context sproozi --cluster="$CLUSTER" --user=sproozi-cli --namespace=sproozi-sessions
sproozi sessions --cluster
```

The last command lists no sessions yet. Any computer with this context can reach
the sessions you start.

### Start a session, then walk away

Make a small repository with a change you haven't committed:

```sh
mkdir ~/sproozi-demo && cd ~/sproozi-demo
git init -b main
printf '# Demo\n' > README.md
git add README.md && git commit -m 'Start'
printf 'Buy milk\nClose laptop\n' > todo.txt
```

Start Codex on it in the cluster:

```sh
sproozi run --cluster --repository demo ~/sproozi-demo
```

Your copy, including the uncommitted `todo.txt`, is uploaded. `demo` is the
name `profile.json` gives this work. Codex opens in your terminal after a few
seconds. Ask it:

```text
Write a small script that prints todo.txt as a numbered list, and test it.
```

Codex doesn't ask you to approve commands: the sandbox and the gateway are the
limits. While it works, press `Ctrl-]` to disconnect. The agent carries on without
you. Close the laptop here if your cluster runs somewhere else.

When you're back, on this computer or another with the `sproozi` context, find
the session and reconnect. The first few characters of its ID are enough:

```sh
sproozi sessions --cluster
sproozi attach ID --cluster
```

A session runs until you stop it. `sproozi stop ID --cluster` keeps the
conversation and files, and `sproozi resume ID --cluster` continues them.

There is no limit on model use either, so a session can keep spending while you're
away. That suits work you start yourself. For an agent that runs by itself, set
[limits](../../cmd/session-profile/README.md).

## 2. Add an MCP server

An agent in the sandbox can't reach the internet, so it can't reach an MCP server
either, until you allow it. You decide which server, which of its tools and which
arguments. This part adds [DeepWiki](https://mcp.deepwiki.com), a public server
that answers questions about GitHub repositories and needs no account.

```text
Codex ──► gateway ──► DeepWiki
            │
            ├─ is mcp.deepwiki allowed for this session?
            ├─ is the tool on the list?
            └─ do the arguments match the rule?
```

Codex is only given the gateway's address. If the server needed a token, the
gateway would hold it.

### Write the rule

The example rule,
[`deepwiki.json`](../../examples/cluster-sessions/deepwiki.json), allows one of
DeepWiki's three tools, for one repository:

```json
"tools": {
  "ask_wiki_question": {
    "arguments": {
      "type": "object",
      "required": ["repoName", "question"],
      "additionalProperties": false,
      "properties": {
        "repoName": {"const": "modelcontextprotocol/go-sdk"},
        "question": {"type": "string", "maxLength": 1000}
      }
    }
  }
}
```

### Turn it on

Three places have to agree: the gateway knows the server's address, the policy
says what is allowed, and the executor gives its sessions the tool.

First, tell the gateway where the server is:

```sh
cd ~/sproozi-start
kubectl -n sproozi-system create configmap sproozi-mcp-servers \
  --from-file=servers.json=sproozi/examples/mcp/servers.json --dry-run=client -o yaml |
  kubectl apply --server-side --force-conflicts --field-manager=sproozi-admin -f -
kubectl -n sproozi-system rollout restart deployment/sproozi-gateway
kubectl -n sproozi-system rollout status deployment/sproozi-gateway --timeout=180s
```

Then add the rule to the policy:

```sh
kubectl -n sproozi-sessions patch agentpolicy cluster-codex --type=merge \
  --patch-file sproozi/examples/cluster-sessions/deepwiki.json
```

Last, have the executor give its sessions the tool. Its settings can't be changed
in place, so the new ones get a new name:

```sh
jq '.allowances["mcp.deepwiki"] = {}' profile.json > profile.new && mv profile.new profile.json
{ kubectl -n sproozi-sessions create configmap sproozi-work-profile-2 \
    --from-file=profile.json=profile.json --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl create -f -
kubectl -n sproozi-sessions patch deployment sproozi-work \
  -p '{"spec":{"template":{"spec":{"volumes":[{"name":"config","configMap":{"name":"sproozi-work-profile-2"}}]}}}}'
kubectl -n sproozi-sessions rollout status deployment/sproozi-work --timeout=300s
```

The first session keeps running, without the new tool. A session gets its tools
when it starts or resumes, so stop and resume it to give it this one. Be careful
the other way round: taking a tool out of the policy ends every running session
that has it, and loses what those sessions haven't saved.

### See it work

Start a new session:

```sh
sproozi run --cluster --repository demo ~/sproozi-demo
```

Ask for something the rule allows:

```text
Use DeepWiki to find out how modelcontextprotocol/go-sdk handles a cancelled call.
```

Codex calls `ask_wiki_question` and answers from the result. Now ask about another
repository:

```text
Use DeepWiki to ask the same about kubernetes/kubernetes.
```

The gateway refuses that call before it reaches DeepWiki, and tells Codex that its
arguments were denied. The agent can't talk its way around the rule, because the
check isn't in the agent.

Disconnect with `Ctrl-]` and read both decisions in the gateway's audit log:

```sh
kubectl -n sproozi-system logs deployment/sproozi-gateway | grep '^{' |
  jq -c 'select(.capability == "mcp.deepwiki") | {timestamp, resource, allowed, denyReason}'
```

To add your own server, see [configured MCP](../reference/configured-mcp.md). It
covers finding a server's tools, tokens, and argument rules.

## 3. Move a session

So far you chose the cluster at the start. Often you don't know yet: you begin on
your laptop, the work grows, and then you have to leave. Moving takes the session
you are already in, with its conversation and unfinished changes, to the other
place.

### Why move

| Move to the cluster when | Move back to your laptop when |
| --- | --- |
| You need to close the laptop. | You want to review the work and use it in your own checkout. |
| The work is long, and you want your battery, fan and memory back. | You'll be somewhere that can't reach the cluster. |
| It needs more memory: with this guide's settings, 2 GB in the cluster and 1 GB on your laptop. | You're done with the long part, and want to free the cluster. |

### Set up your laptop

Set up Sproozi locally, choosing Codex and an API key:

```sh
sproozi init
```

You can move sessions now. To use DeepWiki on your laptop as well, allow it here
with the same rule. **Permissions don't travel with a session.** Each place checks
its own, so a session can only move to a place that also allows what it was started
with.

Stop the local service before you change what it allows. If it says sessions are
active, stop each with `sproozi stop ID` and try again. A session left running
through this change loses its connection to the model:

```sh
sproozi service stop
```

Then change its settings and start it:

```sh
cd ~/sproozi-start
umask 077
ROOT=~/.sproozi
REGISTRY=~/.config/sproozi/mcp-servers.json
mkdir -p ~/.config/sproozi
cp sproozi/examples/mcp/servers.json "$REGISTRY"
jq --arg registry "$REGISTRY" --slurpfile deepwiki sproozi/examples/cluster-sessions/deepwiki.json '
    .allowances["mcp.deepwiki"] = {}
  | .gateway.mcpRegistryFile = $registry
  | .gateway.mcpPolicy = $deepwiki[0].spec.mcpServers' "$ROOT/config.json" > config.new
mv config.new "$ROOT/config.json"
sproozi service start
```

### Move it

Start a session on your laptop, in Docker:

```sh
sproozi run ~/sproozi-demo
```

Give it something to remember:

```text
We're calling this project Heron. Add a heading with that name to README.md, but don't commit it.
```

When Codex has finished, press `Ctrl-]` and move the session. A move needs at
least one finished turn; before that it is refused, and the session runs on.

```sh
sproozi move ID --cluster
sproozi attach ID
```

`attach` needs no `--cluster`: your laptop still owns this session, wherever it
runs. Check that everything came along:

```text
What is this project called, and what have we changed but not committed?
```

Codex knows the name, and `README.md` still has its uncommitted change. Give it
the next job, press `Ctrl-]`, and close the laptop. Later, bring the session back:

```sh
sproozi move ID --local
sproozi attach ID
```

Then [copy the work into your repository](local-sessions.md#copy-a-sessions-work-into-your-repository).

### What happens during a move

1. Sproozi pauses your input and waits for the agent's current turn to finish. A
   move never cuts a turn in half, so if you're in a hurry, move first and then
   give the agent the long job. After two minutes `move` stops waiting and says
   so; run `sproozi recover ID` to carry on with the move.
2. It cuts off the old sandbox's access and stops it, and confirms that it has
   stopped. There are never two copies of the agent working at once.
3. It saves the conversation and the Git workspace: commits, staged and unstaged
   changes, and untracked files.
4. The new place checks its own policy, starts a fresh sandbox with new access,
   and restores the work there.

If the cluster refuses the session, the move ends with the session stopped and
its work saved. `sproozi resume ID` continues it on your laptop, and the message
says [what to fix](#if-something-goes-wrong) before you move it again.

| Comes along | Stays behind |
| --- | --- |
| The conversation | API keys, tokens and permissions |
| Git history, branches and uncommitted changes | Files Git ignores, such as `node_modules`, except single files you named with `run --include-ignored` |
| What is left of the session's limits and deadline, if it has any | Running processes, such as a dev server |
| | Anything installed outside the workspace |

### Move, or start in the cluster?

| | Start in the cluster | Move to the cluster |
| --- | --- | --- |
| Command | `sproozi run --cluster` | `sproozi move ID --cluster` |
| Use it when | You know the work is long, or you'll want it from several computers. | You already started on your laptop. |
| Who owns the session | The cluster. Reconnect from any computer with the context. | Your laptop. Reconnect from that laptop. |
| How it comes home | `sproozi stop ID --cluster`, `sproozi pull ID`, then `sproozi resume ID`. | `sproozi move ID --local`. |

## Clean up

Stop your sessions and delete the cluster. This deletes the work of sessions the
cluster owns, so pull what you want to keep first, and move back any session you
moved there:

```sh
sproozi ls
kind delete cluster --name sproozi
kubectl config delete-context sproozi
kubectl config delete-user sproozi-cli
rm -rf ~/sproozi-start ~/sproozi-demo
```

To remove the local installation as well, see
[remove the installation](local-sessions.md#remove-the-installation).

## If something goes wrong

| You see | Do this |
| --- | --- |
| The gateway or executor doesn't become ready | Read its log: `kubectl -n sproozi-system logs deployment/sproozi-gateway`, or `kubectl -n sproozi-sessions logs deployment/sproozi-work`. Each names the setting that is wrong. |
| `sproozi sessions --cluster` can't find the executor or its context | See the messages in [cluster executor access](../reference/cluster-executors.md#selecting-the-context-and-namespace). |
| `move --cluster` says the cluster refused the session | You set a limit there and the session has none or a larger one, in which case the message names what is limited; or something else about the session isn't allowed in the cluster. The session is stopped with its work kept: run `sproozi resume ID` to carry on where you were. To move it, allow it in the cluster first, then resume and move it again. |
| `move --cluster` says the session has no conversation to move yet | The agent hasn't finished a turn. The session still runs on your laptop: `sproozi attach ID`, let the agent finish one, then move it. |
| A session waits a long time to start | The command that waits says why, and so does `sproozi status ID --cluster` (without `--cluster` for a session you moved there). A first start on a node downloads the image, which can take minutes. The session starts by itself once it can. If no node has room, free some. If the image can't be downloaded, correct its name or the node's access to it. `sproozi cancel ID --cluster` ends the wait instead. |
| A session ends as it starts, with a long message about MCP | The policy names a tool the server doesn't have, or the gateway can't reach the server. The end of the message says which. Fix it, then run `sproozi resume ID --cluster`, or without `--cluster` if the session is on your laptop. |

## Next steps

- [Local sessions](local-sessions.md): sign in with your own subscription, copy work
  back, and set a deadline.
- [Run a task in a cluster](portable-workflows.md): hand over a task with no terminal
  attached, or add a Claude Code executor.
- [Move a live session](session-mobility.md): every rule and recovery step for moves.
- [Security hardening](../reference/security-hardening.md): before you use this for
  real work.
