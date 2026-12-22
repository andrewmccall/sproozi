# Try remote control with your own sign-in

You start Claude Code with Sproozi, sign in once, and control it from your
phone. You can do it on local Docker, on a throwaway cluster, or both.

You need Docker Desktop, Go, Git and Python with PyYAML, and a claude.ai
subscription. The cluster also needs Kind and kubectl.

Everything goes in `~/sproozi-remote-try`. The script doesn't use `~/.sproozi`,
your installed Sproozi service or your Kubernetes contexts.

## 1. Start

From the repository, on Docker:

```sh
hack/experiments/remote-control/try.sh up docker
alias sproozi=~/sproozi-remote-try/sproozi
sproozi run --harness claude-code --remote
```

Or on the cluster:

```sh
hack/experiments/remote-control/try.sh up cluster
alias sproozi=~/sproozi-remote-try/sproozi
sproozi run --cluster --repository sproozi --harness claude-code --remote
```

Stay in that terminal, so that `sproozi` means the test's own copy. On the
cluster, add `--cluster` to every `sproozi` command below.

## 2. Sign in once

Claude Code opens, because it has no sign-in yet.

1. Type `/login` and press Enter.
2. Choose the Claude account with a subscription.
3. Copy the whole link from the terminal into your browser and sign in. In
   Apple's Terminal, hold fn while you select. Claude Code may say that it
   copied the link; it can't.
4. Paste the code back into the terminal and press Enter.
5. Wait for Claude Code's prompt, and then a few seconds more.
6. Press Ctrl-].

The terminal now shows a link and a QR code. Docker and the cluster each need
their own sign-in.

## 3. Use it from your phone

1. Scan the QR code. The session's name is the repository and the first part
   of its ID.
2. Send `Run hostname`. The answer is the name of the container, not your Mac.
   On the cluster it is the name of the Pod.
3. Open the terminal: `sproozi attach ID`. Check that it asks no question about
   a message from another session.
4. Press Ctrl-] to leave, and send another message from the phone.

## 4. Switch it off and on

```sh
sproozi remote ID --off
sproozi remote ID
```

After `--off`, the phone should show that the session is disconnected, and a
message from it should do nothing. The second command shows a link again.

## 5. Stop and continue

```sh
sproozi stop ID
sproozi resume ID --remote
```

Check that the phone shows the earlier conversation.

## 6. Delete everything

First type `/logout` in Claude Code's terminal, for each place where you signed
in. Then:

```sh
unalias sproozi
hack/experiments/remote-control/try.sh down
```

It deletes the sessions, the cluster, the images, the folder and the stored
sign-ins. If it stops with an error, run it again.

Then look at <https://claude.ai/settings/account>, under "Where you're logged
in". Log out any entry from today that you don't know. Anthropic doesn't say
whether a Claude Code sign-in always appears there; "Log out of all devices"
ends every one.

## The offline proof

`lab/prove.py WORK EVIDENCE` runs the same setup against a fake vendor with an
invented sign-in, checks every step on the cluster and a move between the two
places, and deletes it all.
