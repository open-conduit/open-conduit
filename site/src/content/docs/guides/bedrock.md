---
title: Run it on Amazon Bedrock in your own cluster
description: Run the daemon on EKS with Claude on Amazon Bedrock, from an empty cluster to an agent's first pull request, with the answers a security reviewer will ask for.
---

This guide runs Open Conduit in your own EKS cluster, working GitHub issues with Claude through Amazon Bedrock. Every model call goes to Bedrock in your AWS account. It builds on [Run it on a cluster](../headless/), which explains the image, the volume and the Kubernetes example used here. If you are here to review a deployment, go to [For your security reviewer](#for-your-security-reviewer).

:::caution
This guide was checked against the code and not run on a real AWS account or cluster. The daemon and Claude Code were run with this page's AWS settings against a stand-in for AWS, which checked each request's signature. The IAM policies and EKS steps come from AWS's documentation. [Tell us](../../reference/help/) what you hit.
:::

The examples use the account `111122223333`, the region `us-east-1`, the repository `acme/web` and the namespace `open-conduit`. Change them to yours everywhere they appear.

You need:

- an EKS cluster with a default StorageClass that makes EBS volumes, and `kubectl` and the AWS CLI signed in to it from your own machine (the image needs neither)
- an AWS account where you can create IAM roles
- a GitHub repository where you can install an App

## 1. Choose the model and pin it

In the Amazon Bedrock console, open the model catalog in your region, choose the Claude model and submit Anthropic's use case form if it asks for one.

**Pin the model's full ID.** A binding's model is `opus` unless you set it, and on Bedrock Claude Code turns that into a default of its own. That default changes between releases, and your account may not have access to it. It may also have retention rules you can't accept: as of January 2027 Anthropic's page says that the default Opus keeps prompts and responses unless your account is confirmed for zero data retention, and that Bedrock rejects it when retention is off. Model IDs and these rules change, so read [Claude Code on Amazon Bedrock](https://code.claude.com/docs/en/amazon-bedrock) before you choose.

This guide pins `us.anthropic.claude-opus-5-5`. The `us.` makes it an inference profile: Bedrock may process a request in any of the profile's US regions, not only yours. Pick the prefix that matches where your data may go.

## 2. Create the two IAM roles

| Role | Who uses it | What it may do |
| --- | --- | --- |
| `open-conduit-pod` | the daemon, as its pod's identity | assume the other role |
| `open-conduit-agent` | each run, for 15 minutes at a time | call the pinned model |

Create `open-conduit-pod` first, because the other role's trust policy names it. Its permissions:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": ["sts:AssumeRole", "sts:TagSession"],
     "Resource": "arn:aws:iam::111122223333:role/open-conduit-agent"}
  ]
}
```

Its trust policy depends on how your cluster gives a pod a role. Use one of these.

**EKS Pod Identity.** The cluster needs the Pod Identity Agent add-on, which EKS Auto Mode already has.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Principal": {"Service": "pods.eks.amazonaws.com"},
     "Action": ["sts:AssumeRole", "sts:TagSession"]}
  ]
}
```

Then tie the role to the service account:

```sh
aws eks create-pod-identity-association --cluster-name my-cluster \
  --namespace open-conduit --service-account open-conduit \
  --role-arn arn:aws:iam::111122223333:role/open-conduit-pod
```

**IRSA.** The cluster needs an IAM OIDC provider. Put its address in place of `oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE`:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow",
     "Principal": {"Federated": "arn:aws:iam::111122223333:oidc-provider/oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE"},
     "Action": "sts:AssumeRoleWithWebIdentity",
     "Condition": {"StringEquals": {
       "oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE:aud": "sts.amazonaws.com",
       "oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE:sub": "system:serviceaccount:open-conduit:open-conduit"}}}
  ]
}
```

Now create `open-conduit-agent`. Its trust policy lets only the pod's role assume it, and lets the session carry tags that name the run:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::111122223333:role/open-conduit-pod"},
     "Action": ["sts:AssumeRole", "sts:TagSession"]}
  ]
}
```

Its permissions cover the inference profile and the model behind it in each of the profile's regions:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow",
     "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream", "bedrock:GetInferenceProfile"],
     "Resource": ["arn:aws:bedrock:us-east-1:111122223333:inference-profile/us.anthropic.claude-opus-5-5",
                  "arn:aws:bedrock:*::foundation-model/anthropic.claude-opus-5-5",
                  "arn:aws:bedrock:us-east-1:111122223333:project/*"]},
    {"Effect": "Allow", "Action": "bedrock:ListInferenceProfiles", "Resource": "*"}
  ]
}
```

The first call to a model can also need the AWS Marketplace permissions in the policy on [Anthropic's page](https://code.claude.com/docs/en/amazon-bedrock). Make that call yourself, with an administrator's role, rather than give them to agents.

As each turn starts, Claude Code also tries some Sonnet and Haiku models with a one-token request. This policy refuses those. The turn goes on with the pinned model, and CloudTrail shows the refusals.

## 3. Give it access to GitHub

Create a GitHub App and install it on `acme/web` only, following [steps 1 and 2 of the GitHub bot guide](../github-bot/#1-create-the-app), with these permissions as well: **Checks** and **Commit statuses**, both read-only. Note the App ID and download its private key. Agents push and open pull requests as this App.

The daemon also keeps a checkout of the repository, and fetches it with git's own credentials rather than the App's. For that, create a fine-grained personal access token with access to `acme/web` only and **Contents** read-only.

Protect your main branch. Agents can push to any branch GitHub leaves unprotected.

## 4. Write the config

Save this as `config.json`. An issue is worked only when someone gives it the `agent` label, and only if [its author is trusted](../../workflows/github/#what-gets-picked-up).

```json
{
  "version": 1,
  "settings": {
    "concurrency": 2,
    "extensions": {
      "aws": {"pass_env": ["AWS_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
                           "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"]}
    }
  },
  "connections": [
    {"id": "github", "type": "github", "config": {"auth": "app", "app_id": "123456", "git": "bot"},
     "secret_refs": {"app_private_key": "env:GITHUB_APP_KEY"}},
    {"id": "aws-main", "type": "aws", "config": {"region": "us-east-1"}, "secret_refs": {}}
  ],
  "scopes": [
    {
      "id": "web",
      "name": "acme/web",
      "secret_refs": {},
      "authorization": {
        "connections": ["github", "aws-main"],
        "operations": ["@github.author", "github.git.credential", "aws.credentials"],
        "read_scopes": []
      },
      "extensions": [
        {"name": "web", "type": "github", "connection": "github", "secret_names": [],
         "config": {"namespace": "github/github.com/acme/web", "scope": "web", "repo": "acme/web",
                    "labels": {"require": ["agent"]}}},
        {"name": "aws", "type": "aws", "connection": "aws-main", "secret_names": [],
         "config": {"accounts": ["111122223333"], "roles": [
           {"name": "bedrock", "arn": "arn:aws:iam::111122223333:role/open-conduit-agent",
            "for_bindings": ["agent"], "tag_session": true,
            "models": ["us.anthropic.claude-opus-5-5"]}
         ]}}
      ],
      "routes": [
        {"name": "issues", "handler": "github", "binding": "agent", "active_policy": "inject", "config": {}}
      ],
      "bindings": [
        {
          "name": "agent",
          "executor": "claude-code",
          "connection": "github",
          "requires": {"toolbelt": "mcp", "inject": true, "resume": true, "workspace": true},
          "operations": ["@github.author", "github.git.credential", "aws.credentials"],
          "secret_names": [],
          "config": {
            "playbook": "work-issue",
            "branch": "agent/issue-{number}",
            "model": "us.anthropic.claude-opus-5-5",
            "env": {
              "CLAUDE_CODE_USE_BEDROCK": "1",
              "AWS_REGION": "us-east-1",
              "AWS_PROFILE": "bedrock",
              "ANTHROPIC_DEFAULT_OPUS_MODEL": "us.anthropic.claude-opus-5-5",
              "ANTHROPIC_DEFAULT_SONNET_MODEL": "us.anthropic.claude-opus-5-5",
              "ANTHROPIC_DEFAULT_HAIKU_MODEL": "us.anthropic.claude-opus-5-5",
              "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
              "CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL": "1"
            },
            "extra_args": ["--settings", "{\"skipWebFetchPreflight\": true}"]
          },
          "resource": {"provider": "git", "config": {"checkout": "/home/conduit/repos/web", "mode": "work"}}
        }
      ]
    }
  ]
}
```

- **`settings.extensions.aws.pass_env`** lets the `aws` extension see the pod's role. Without it, doctor says there is no base identity. The list holds the names for both IRSA and Pod Identity, and the ones your cluster doesn't set are ignored:

  | | Names |
  | --- | --- |
  | IRSA | `AWS_REGION`, `AWS_ROLE_ARN`, `AWS_WEB_IDENTITY_TOKEN_FILE` |
  | EKS Pod Identity | `AWS_REGION`, `AWS_CONTAINER_CREDENTIALS_FULL_URI`, `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE` |

- **`AWS_PROFILE`** is the role's `name` in the `aws` entry. Claude Code asks for credentials through that profile, and again when they expire ([AWS extension](../../architecture/aws-extension/)).
- **`model`** pins the turns. The three `ANTHROPIC_DEFAULT_…` variables pin subagents and background tasks, which ask for a model by family. To give those a cheaper model, name it there, in the role's policy and in `models`.
- **`models`** on the role is what doctor tries in step 6.
- **The last two variables and `extra_args`** turn off connections to Anthropic that Bedrock doesn't need ([what each one does](#what-connects-to-where)).

## 5. Deploy it

Save the [Kubernetes example](../headless/#a-kubernetes-example) as `open-conduit.yaml`, with a real version in place of `X.Y.Z`. These two files add what Bedrock and GitHub need. `kustomization.yaml`:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: open-conduit
resources: [open-conduit.yaml, service-account.yaml]
patches:
  - path: bedrock-patch.yaml
```

`service-account.yaml`:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: open-conduit
  annotations:                      # for IRSA only; Pod Identity needs none
    eks.amazonaws.com/role-arn: arn:aws:iam::111122223333:role/open-conduit-pod
```

`bedrock-patch.yaml`, with the same version as `open-conduit.yaml`:

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: open-conduit
spec:
  template:
    spec:
      serviceAccountName: open-conduit
      initContainers:
        - name: checkout            # clones the repository the first time
          image: ghcr.io/open-conduit/open-conduit:X.Y.Z
          command: [sh, -ec]
          args:
            - |
              git config --global credential.https://github.com.helper \
                '!f() { test "$1" = get && echo username=x-access-token && echo "password=$(cat /etc/github-read/token)"; }; f'
              test -d "$HOME/repos/web/.git" ||
                git clone https://github.com/acme/web.git "$HOME/repos/web"
          volumeMounts:
            - {name: home, mountPath: /home/conduit}
            - {name: github-read, mountPath: /etc/github-read, readOnly: true}
      containers:
        - name: open-conduit
          env:
            - {name: AWS_REGION, value: us-east-1}
            - {name: OPEN_CONDUIT_NO_TELEMETRY, value: "1"}
          volumeMounts:
            - {name: github-read, mountPath: /etc/github-read, readOnly: true}
      volumes:
        - name: github-read
          secret: {secretName: open-conduit-github-read}
```

Create the namespace, the config and the secrets, then apply:

```sh
kubectl create namespace open-conduit
kubectl config set-context --current --namespace open-conduit
kubectl create configmap open-conduit --from-file=config.json
kubectl create secret generic open-conduit --from-file=GITHUB_APP_KEY=acme-agents.private-key.pem
kubectl create secret generic open-conduit-github-read --from-file=token=github-read-token
kubectl apply -k .
kubectl rollout status statefulset/open-conduit
```

The file `github-read-token` holds the token from step 3 and nothing else.

The image has git, Node and Claude Code. If agents need your project's compilers or package managers to run its tests, [build an image from it](../headless/#the-image).

## 6. Check it before the first issue

```sh
kubectl exec open-conduit-0 -- open-conduit doctor --check-secrets
```

These lines cover the path to the model:

| Check | What `ok` means |
| --- | --- |
| `aws` | The daemon has the pod's role. It names the role. |
| `aws-roles` | That role can assume `open-conduit-agent`. |
| `aws-models` | `open-conduit-agent` called the pinned model in the connection's region. |
| `github-auth` | The App signs in and can read the repository. |

Only a real call proves that the role's policy, the account's access and the region all fit, so `aws-models` makes one for each model the role lists. It sends one word and asks for one token back, which costs a small fraction of a cent each time. A refusal gives AWS's error code and what to look at:

| `aws-models` says | Look at |
| --- | --- |
| `403` | the role's policy, and whether the account has access to the model |
| `400` or `404` | the model's ID, the region, the use case form and the account's data retention setting |
| `429` | the account's quota for the model |

`claude-code-auth` says `not_checked` for a Bedrock binding. That is expected, because `aws-models` makes that check.

## 7. Work an issue

Open a small issue on `acme/web` and give it the `agent` label. The daemon looks for news every minute, and hears at once with [a webhook](#what-must-reach-the-daemon). To start an issue at once, whatever its labels:

```sh
kubectl exec open-conduit-0 -- open-conduit claim 12
kubectl exec open-conduit-0 -- open-conduit work list
```

The agent comments on the issue, works on the branch `agent/issue-12` and opens a pull request as your App. If a turn fails, `open-conduit work list` and the run's outcome say why. A refusal from Bedrock names the permission, the model and the region to look at.

To change the config later, update the ConfigMap, wait about a minute for the pod to see it, then apply it. Restarting the pod doesn't:

```sh
kubectl create configmap open-conduit --from-file=config.json --dry-run=client -o yaml | kubectl apply -f -
kubectl exec open-conduit-0 -- open-conduit config apply /etc/open-conduit/config.json
```

## On ECS instead

The config is the same but for one line, and the two roles have the same permissions. These differ:

| | On ECS |
| --- | --- |
| `pass_env` | `["AWS_REGION", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"]` |
| The pod's role | the task role (not the execution role), whose trust policy names the service `ecs-tasks.amazonaws.com` |
| Service account, association, annotation | none |
| `GITHUB_APP_KEY` | an entry in the container's `secrets` |
| `config.json` and the read token | files on a volume, mounted at `/etc/open-conduit` and `/etc/github-read` |
| The checkout | a container that runs the same script first, with `dependsOn` and the condition `SUCCESS` |
| State | an EBS volume, [not EFS](../headless/#one-replica-one-volume), and one task at a time |
| `kubectl exec` | `aws ecs execute-command` |

## For your security reviewer

This describes the deployment above. [Security model](../../start/security/) covers Open Conduit in general.

### What connects to where

| From | To | Why | To turn it off |
| --- | --- | --- | --- |
| Claude Code | `bedrock-runtime.us-east-1.amazonaws.com` | every model call | needed |
| Claude Code | `bedrock.us-east-1.amazonaws.com` | lists inference profiles as a turn starts | block it; turns go on without it |
| Claude Code | `api.anthropic.com` | before each WebFetch, sends the page's hostname to check it against a blocklist, whichever provider is in use | off here, with `skipWebFetchPreflight` |
| Claude Code | `api.anthropic.com` | now and then, fetches a list of plugins | off here, with `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` |
| Daemon | `sts.us-east-1.amazonaws.com` | assumes the agent's role | needed |
| Daemon | `bedrock-runtime.us-east-1.amazonaws.com` | only `doctor --check-secrets`, for `aws-models` | leave out `models` |
| Daemon, and git in a run | `api.github.com`, `github.com` | issues, pull requests, code | needed |
| Daemon | `eu.i.posthog.com` | [anonymous usage counts](../../reference/telemetry/) | off here, with `OPEN_CONDUIT_NO_TELEMETRY` |
| Daemon | GitHub's releases | looks for a newer version | off in the image, which runs with `--no-updates` |
| An agent | anything | what it chooses to run or fetch, such as a package install | your network's rules |

The Claude Code rows are what versions 2.1.311 and 2.1.358 did against the stand-in. On Bedrock, [its own page](https://code.claude.com/docs/en/data-usage) says metrics, error reports and feedback are off by default.

Nothing in Open Conduit limits where an agent in this pod can connect. Use a security group, a network policy or an egress proxy that allows only the hosts above and the package registries you need. VPC endpoints for `bedrock-runtime`, `bedrock` and `sts` keep the AWS calls off the internet.

### Where a run executes, and what it can read

**A run is a process in the daemon's own container, as the same user.** It isn't isolated from the daemon. It can read:

- the repository, and every other piece of Work's workspace on the volume
- the daemon's state and its operator token, with which it could change the config
- the daemon's environment, including the GitHub App's private key
- the read-only GitHub token
- the pod's own AWS identity

So treat the pod as the boundary: what an agent can reach is what the pod can reach. That is why the pod's role may only assume the agent's role, the App is installed on one repository, and main is protected.

To separate runs from the daemon, [run them on another machine](../remote-runners/) over SSH. They then get their own workspace, toolbelt token and short-lived credentials, and none of the daemon's. The Docker and process sandboxes don't work in a pod, and nothing yet starts each run in a pod of its own ([where the runs go](../headless/#where-the-runs-go)).

### Which credentials an agent holds

| Credential | Can the agent read it? | How long it lasts |
| --- | --- | --- |
| AWS credentials for `open-conduit-agent` | yes | 15 minutes, then it asks again; at most an hour if you raise `duration`, because one role assumes the other |
| GitHub token for git | no: [the daemon signs git's requests](../github-bot/#push-and-commit-as-the-bot) | until the run ends |
| Toolbelt token, which calls the operations the binding lists | yes | until the attempt ends |
| The pod's own credentials, listed above | yes, because it shares the pod | until you rotate them |

There is no Anthropic key or sign-in anywhere.

### What is recorded, and for how long

| Record | Where | Kept |
| --- | --- | --- |
| Logs and transcripts of each run, which hold prompts and code | the volume | until 14 days after the Work finishes, or until it has had 20 newer attempts ([settings](../../architecture/observability-history/#retention)) |
| The history of Work, runs and events, with the issue text that came in | the volume | until you [erase it](../../architecture/observability-history/#erasing-one-piece-of-work) |
| Each AWS credential handed out: Work, run, role, session name, access key ID and expiry, never the secret | the volume | 90 days |
| Claude Code's own session files | `~/.claude` on the volume | 30 days, by Claude Code's default |
| Administrative changes and refused requests | the [audit ledger](../../architecture/observability-history/#audit-ledger), on the volume | not removed |
| Daily backups, which hold most of the above | the volume, until you [copy them elsewhere](../backups/) | see [Backups](../backups/) |
| Every model call, without its text | CloudTrail, as a management event | your trail's setting |

Open Conduit doesn't encrypt the volume or its backups. Use an encrypted StorageClass.

**From a CloudTrail entry to a run.** The caller's ARN ends with the session name, `oc.agent.<Work ID>`, where `agent` is the binding. Characters IAM doesn't allow become `-`, and a long ID keeps its end after a short digest. With `tag_session`, the `AssumeRole` event also has the full Work ID in the tag `open-conduit:work` and the run in `open-conduit:execution`. Look either up with `open-conduit work get ID`. A session called `open-conduit-doctor` is a doctor check. An agent that took the pod's identity for itself could choose another name, so rely on these only as far as you trust the pod.

### What must reach the daemon

Nothing. As configured here it asks GitHub for news every minute, and you can delete the example's Service.

For news within seconds, [add a webhook](../headless/#reach-it). Then one address must be reachable from GitHub: the webhook listener on port 8787, which serves no other API. The daemon verifies GitHub's HMAC signature on each delivery with a secret you choose, before it parses the body, and answers a wrong one with `401` ([details](../../architecture/github-extension/#push)). Keep the probe port, 8080, inside the cluster.
