---
title: "Cross-Account Istio Resource Management with IRSA: Secure Multi-Cluster Operations"
date: 2026-04-20
draft: false
tags: ["irsa", "cross-account", "aws", "kubernetes", "security", "multi-cluster", "iam"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Let a controller in one AWS account manage Istio routing resources in an EKS cluster in another account, using IRSA, an EKS access entry and namespaced RBAC, with no cross-account AssumeRole chain. Covers auditing, network reachability and a Go client."
ShowToc: true
TocOpen: false
---

## The Challenge: Managing Istio Across AWS Accounts

Imagine you're running Kubernetes clusters in multiple AWS accounts. Your architecture looks something like this:

- **Account 1**: Your platform team's central EKS cluster running a custom controller
- **Account 2**: Your production EKS cluster running Istio and the actual applications

Your controller (in Account 1) needs to create and manage Istio routing resources (VirtualServices, DestinationRules) in the production cluster (Account 2). The challenge: **How do you let a pod in one AWS account safely access and modify Kubernetes resources in a cluster that belongs to a different AWS account?**

### The Wrong Way (And Why It Fails)

Without proper security, teams often resort to:
- **Hardcoding AWS credentials** in the controller deployment (massive security risk!)
- **Long-lived IAM access keys** in Kubernetes secrets (readable by anyone with access to the Secret or etcd)
- **Cluster-admin for the remote identity**, because scoping RBAC is "later" work (it never happens)
- **No audit trail** of who changed what (compliance nightmare)

### The Right Way: IRSA + an EKS Access Entry

**IRSA** (IAM Roles for Service Accounts) gives a pod temporary credentials for an IAM role in Account 1. The useful part: the EKS cluster in Account 2 can **map that Account 1 role directly** to a Kubernetes user and group, using an [EKS access entry](https://docs.aws.amazon.com/eks/latest/userguide/access-entries.html). No cross-account `sts:AssumeRole` chain is needed for Kubernetes API access.

1. The controller's ServiceAccount is annotated with an IAM role in Account 1
2. AWS STS verifies the pod's projected ServiceAccount token against the cluster's OIDC provider (`AssumeRoleWithWebIdentity`)
3. The pod receives temporary credentials, which the AWS SDK refreshes automatically
4. The controller uses them to mint an EKS authentication token for the Account 2 cluster
5. Account 2's access entry recognizes the Account 1 role and maps it to a Kubernetes user and group
6. Namespaced RBAC limits that group to routing resources in the namespaces the controller owns
7. The credential exchange is recorded in Account 1's CloudTrail; the Kubernetes API calls are recorded in Account 2's EKS audit log, once you enable it

> **IRSA or EKS Pod Identity?** [EKS Pod Identity](https://docs.aws.amazon.com/eks/latest/userguide/pod-identities.html) is AWS's newer mechanism for giving pods IAM credentials, and it needs no OIDC provider per cluster. IRSA is still supported. Either way the pod ends up with credentials for an IAM role in Account 1, so everything from Step 4 onwards is the same. This post uses IRSA.

---

## What is IRSA? (The Concepts)

### Kubernetes Service Accounts Meet AWS IAM

**Kubernetes Service Accounts** are how pods authenticate within a cluster. They're like "pod identities" that allow the Kubernetes API to know which pod is making a request.

**IRSA** connects this Kubernetes identity to AWS IAM roles:

```
Kubernetes Service Account (annotated with a role ARN)
        ↓ (EKS pod identity webhook injects a projected token + env vars)
Projected ServiceAccount token (a JWT signed by the cluster's OIDC issuer)
        ↓ (sts:AssumeRoleWithWebIdentity)
AWS STS (verifies the JWT against the IAM OIDC provider)
        ↓
IAM Role trust policy (checks the token's sub and aud)
        ↓
Temporary AWS Credentials
```

### Why IRSA is Better Than Static Keys

| Aspect | Static Credentials | IRSA |
|--------|-------------------|------|
| **Credential Storage** | Long-lived keys in Secrets | Short-lived credentials, fetched at runtime |
| **Credential Rotation** | Manual (usually never happens) | Automatic: the SDK re-exchanges the token before credentials expire |
| **Credential Scope** | Whatever the key's user can do | Limited by the role's policies and trust policy |
| **Audit Trail** | Key usage in CloudTrail, attributed to a shared user | `AssumeRoleWithWebIdentity` in CloudTrail, tied to a specific ServiceAccount |
| **Operational Overhead** | High (key rotation, secret management) | Low (handled by AWS/Kubernetes) |

### The OIDC Provider (Non-Technical Explanation)

Your EKS cluster runs an **OIDC issuer**, a trusted identity verification system. When a pod needs AWS credentials:

1. Kubernetes gives the pod a signed token saying "This is ServiceAccount Y in namespace X", with the audience `sts.amazonaws.com`
2. The pod presents this token to AWS STS
3. AWS checks: "Is this token signed by an issuer I've been told to trust, and does the role's trust policy allow this ServiceAccount?"
4. If yes, AWS returns temporary credentials

No passwords or keys needed. Just cryptographic proof of identity.

---

## Architecture Overview: The Complete Picture

```mermaid
graph LR
    subgraph Acct1["📍 Account 1<br/>(Controller)"]
        SA["Service<br/>Account"]
        OIDC["IAM OIDC<br/>Provider"]
        ROLE["IAM Role<br/>controller-role"]
    end

    subgraph Acct2["📍 Account 2<br/>(Istio)"]
        AE["EKS Access<br/>Entry"]
        RBAC["Namespaced<br/>RBAC"]
        RESOURCE["VirtualService /<br/>DestinationRule"]
    end

    STS["AWS STS"]

    SA -->|projected token| STS
    STS -->|verifies via| OIDC
    STS -->|credentials for| ROLE
    ROLE -->|EKS token| AE
    AE -->|user + group| RBAC
    RBAC -->|controls| RESOURCE

    style Acct1 fill:#e1f5ff
    style Acct2 fill:#fff3e0
    style STS fill:#f3e5f5
```

**The Flow**

1. **Service Account** (Account 1): The controller pod's Kubernetes identity
2. **STS + OIDC provider**: AWS validates the pod's token and issues temporary credentials for `controller-role`
3. **EKS token**: The controller signs an STS `GetCallerIdentity` request with those credentials. That presigned URL *is* the bearer token for the Account 2 API server
4. **Access entry**: Account 2's EKS cluster maps `controller-role` to the user `cross-account-controller` in group `istio-managers`
5. **RBAC**: Limits that group to VirtualServices and DestinationRules in specific namespaces

**Key Benefit**: No role-to-role assumption for Kubernetes access. The Account 1 role is directly mapped to a Kubernetes identity in Account 2.

---

## Complete Setup Guide: Step-by-Step

### Prerequisites

You need:
- Two AWS accounts (Account 1 and Account 2), each with an EKS cluster
- `kubectl` configured for both clusters
- The AWS CLI v2, with credentials for both accounts
- `eksctl` (for the OIDC provider step)
- `jq` (for decoding a token while debugging)
- **Network reachability** from the Account 1 cluster to the Account 2 API endpoint:
  - **Private endpoint**: VPC peering or a Transit Gateway between the two VPCs, plus an inbound rule on the Account 2 cluster security group allowing TCP 443 from the Account 1 node or pod CIDRs. DNS for the private endpoint also has to resolve from Account 1's VPC.
  - **Public endpoint**: restrict `publicAccessCidrs` on the Account 2 cluster to Account 1's NAT gateway egress IPs, rather than leaving it open to `0.0.0.0/0`.

Set these variables once. Every command below uses them:

```bash
export ACCOUNT_ID_1="111111111111"     # controller account
export ACCOUNT_ID_2="222222222222"     # Istio / workload account
export REGION="us-east-1"
export CLUSTER_1="your-cluster-1"
export CLUSTER_2="your-cluster-2"
export ROLE_NAME="controller-role"
```

### Account 1 Setup: The Controller Side

#### Step 1: Associate an IAM OIDC Provider with Cluster 1

```bash
# In Account 1
eksctl utils associate-iam-oidc-provider \
  --cluster "$CLUSTER_1" --region "$REGION" --approve

# Record the issuer ID for the trust policy
OIDC_ID=$(aws eks describe-cluster --name "$CLUSTER_1" --region "$REGION" \
  --query 'cluster.identity.oidc.issuer' --output text | cut -d '/' -f 5)
echo "OIDC ID: $OIDC_ID"
```

`eksctl` creates the IAM OIDC provider for you, so there's no certificate thumbprint to look up and hardcode.

#### Step 2: Create the Controller Role in Account 1

```bash
cat > trust-policy.json <<EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {
        "Federated": "arn:aws:iam::${ACCOUNT_ID_1}:oidc-provider/oidc.eks.${REGION}.amazonaws.com/id/${OIDC_ID}"
      },
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": {
          "oidc.eks.${REGION}.amazonaws.com/id/${OIDC_ID}:sub": "system:serviceaccount:default:controller-sa",
          "oidc.eks.${REGION}.amazonaws.com/id/${OIDC_ID}:aud": "sts.amazonaws.com"
        }
      }
    }
  ]
}
EOF

aws iam create-role \
  --role-name "$ROLE_NAME" \
  --assume-role-policy-document file://trust-policy.json
```

The heredoc delimiter is unquoted, so the shell substitutes the variables directly. No `sed -i` step is needed (which behaves differently on macOS and Linux anyway).

The role needs **no IAM permission policy** for this use case. Authenticating to EKS only requires signing an STS `GetCallerIdentity` request, which every principal can do. Authorization happens in Account 2's cluster, through the access entry and RBAC.

#### Step 3: Deploy the Service Account and Controller (Account 1)

The controller doesn't call `eks:DescribeCluster` on the Account 2 cluster. That call would need Account 2 permissions, and EKS has no resource-based policies to grant them to an Account 1 role. Instead, give the controller the target endpoint and CA as configuration.

Export them from Account 2 (with Account 2 credentials):

```bash
# In Account 2
aws eks describe-cluster --name "$CLUSTER_2" --region "$REGION" \
  --query 'cluster.endpoint' --output text > endpoint.txt
aws eks describe-cluster --name "$CLUSTER_2" --region "$REGION" \
  --query 'cluster.certificateAuthority.data' --output text | base64 --decode > ca.crt
```

Then create a ConfigMap in the controller's cluster (Account 1). The CA certificate is public, so a ConfigMap is fine:

```bash
# In Account 1's cluster
kubectl create configmap target-cluster -n default \
  --from-file=ca.crt \
  --from-literal=endpoint="$(cat endpoint.txt)"
```

Now the controller manifests. The only IRSA-specific line is the ServiceAccount annotation: the EKS pod identity webhook sees it and injects the projected token volume plus `AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE` into the pod. Don't add those by hand.

```yaml
# controller-setup.yaml (Account 1, Cluster 1)
apiVersion: v1
kind: ServiceAccount
metadata:
  name: controller-sa
  namespace: default
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::${ACCOUNT_ID_1}:role/${ROLE_NAME}

---
# Leader election: only one replica acts at a time
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: traffic-mgmt-controller-leader-election
  namespace: default
rules:
- apiGroups: ["coordination.k8s.io"]
  resources: ["leases"]
  verbs: ["get", "create", "update"]

---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: traffic-mgmt-controller-leader-election
  namespace: default
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: traffic-mgmt-controller-leader-election
subjects:
- kind: ServiceAccount
  name: controller-sa
  namespace: default

---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: traffic-mgmt-controller
  namespace: default
spec:
  replicas: 2
  selector:
    matchLabels:
      app: traffic-mgmt-controller
  template:
    metadata:
      labels:
        app: traffic-mgmt-controller
    spec:
      serviceAccountName: controller-sa
      volumes:
      - name: target-cluster
        configMap:
          name: target-cluster
      containers:
      - name: controller
        image: your-org/traffic-mgmt-controller:latest
        volumeMounts:
        - name: target-cluster
          mountPath: /etc/target-cluster
          readOnly: true
        env:
        - name: AWS_ROLE_SESSION_NAME
          value: cross-account-istio-manager
        - name: AWS_REGION
          value: ${REGION}
        - name: TARGET_CLUSTER_NAME
          value: ${CLUSTER_2}
        - name: TARGET_CLUSTER_ENDPOINT
          valueFrom:
            configMapKeyRef:
              name: target-cluster
              key: endpoint
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
        - name: POD_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        resources:
          requests:
            cpu: 100m
            memory: 128Mi
          limits:
            cpu: 500m
            memory: 512Mi
```

Substitute the variables and apply:

```bash
envsubst < controller-setup.yaml | kubectl apply -f -
```

### Account 2 Setup: The Target Side

#### Step 4: Create an EKS Access Entry for the Account 1 Role

[Access entries](https://docs.aws.amazon.com/eks/latest/userguide/access-entries.html) are the current way to grant IAM principals access to an EKS cluster. They're managed through the EKS API (and so through Terraform, CloudFormation or CDK), and unlike a hand-edited `aws-auth` ConfigMap, a typo can't lock everyone out of the cluster. A `STANDARD` access entry can name a principal from another account.

```bash
# In Account 2: make sure the cluster accepts access entries
# (skip if authenticationMode is already API or API_AND_CONFIG_MAP)
aws eks update-cluster-config --name "$CLUSTER_2" --region "$REGION" \
  --access-config authenticationMode=API_AND_CONFIG_MAP
# Note: this change is one-way. You can't switch back to CONFIG_MAP.

# Map the Account 1 role to a Kubernetes user and group
aws eks create-access-entry \
  --cluster-name "$CLUSTER_2" --region "$REGION" \
  --principal-arn "arn:aws:iam::${ACCOUNT_ID_1}:role/${ROLE_NAME}" \
  --type STANDARD \
  --username cross-account-controller \
  --kubernetes-groups istio-managers
```

Don't associate an EKS access policy with this entry. Its permissions come only from the RBAC in Step 5.

**Fallback: the `aws-auth` ConfigMap.** On clusters still in `CONFIG_MAP` authentication mode, add the same mapping to `aws-auth` instead. Prefer `eksctl create iamidentitymapping` (or your IaC) over `kubectl edit`, because a malformed `aws-auth` can lock out every IAM user, including you:

```yaml
mapRoles: |
  # ... existing roles ...
  - rolearn: arn:aws:iam::${ACCOUNT_ID_1}:role/${ROLE_NAME}
    username: cross-account-controller
    groups:
      - istio-managers
```

There's no need to list `system:authenticated`: Kubernetes adds every authenticated user to that group automatically.

#### Step 5: Create Namespaced RBAC in the Account 2 Cluster

Give the controller exactly what it needs: **VirtualServices and DestinationRules, only in the namespaces it owns**. Use a Role and RoleBinding per namespace, never a ClusterRoleBinding.

What this deliberately leaves out, and why:

- **AuthorizationPolicy, PeerAuthentication, RequestAuthentication**: write access to these is mesh security admin. An AuthorizationPolicy in the root namespace (`istio-system`) applies mesh-wide, and deleting a DENY policy opens traffic.
- **Gateway and ServiceEntry**: these can expose services externally or redirect traffic for hosts the controller doesn't own.
- **`istio-system`**: no access at all.

```yaml
# istio-rbac.yaml (Account 2, Cluster 2). Repeat per namespace the controller owns.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: istio-routing-manager
  namespace: production
rules:
- apiGroups: ["networking.istio.io"]
  resources: ["virtualservices", "destinationrules"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
- apiGroups: [""]
  resources: ["services"]
  verbs: ["get", "list", "watch"]

---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: istio-routing-manager
  namespace: production
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: istio-routing-manager
subjects:
- kind: Group
  name: istio-managers
  apiGroup: rbac.authorization.k8s.io
```

```bash
kubectl apply -f istio-rbac.yaml
```

RBAC can't look inside an object, so even a namespaced VirtualService can bind to a shared ingress Gateway in another namespace. If you want to forbid that too, add a [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) (GA since Kubernetes 1.30) that applies only to this user. For example, allow it to create mesh-internal routes only:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: cross-account-controller-mesh-routes-only
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: ["networking.istio.io"]
      apiVersions: ["*"]
      operations: ["CREATE", "UPDATE"]
      resources: ["virtualservices"]
  matchConditions:
  - name: only-cross-account-controller
    expression: "request.userInfo.username == 'cross-account-controller'"
  validations:
  - expression: "!has(object.spec.gateways) || object.spec.gateways.all(g, g == 'mesh')"
    message: "cross-account-controller may only create mesh-internal routes (no gateway bindings)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: cross-account-controller-mesh-routes-only
spec:
  policyName: cross-account-controller-mesh-routes-only
  validationActions: ["Deny"]
```

#### Step 6: Turn On EKS Audit Logging in Account 2

Kubernetes API calls, such as creating a VirtualService, are **not** CloudTrail events. They're recorded in the EKS control plane **audit log**, which is delivered to CloudWatch Logs only if you enable it:

```bash
# In Account 2
aws eks update-cluster-config --name "$CLUSTER_2" --region "$REGION" \
  --logging '{"clusterLogging":[{"types":["audit"],"enabled":true}]}'
```

Audit logs go to the log group `/aws/eks/<cluster-name>/cluster`. CloudWatch Logs ingestion and storage are billed, and the audit log is verbose, so set a retention period on that log group.

---

## Real-World Example: Traffic Management Controller

Here's a minimal controller in Go. It:

- loads IRSA credentials with **aws-sdk-go-v2** (aws-sdk-go v1 reached end of support on 2025-07-31),
- generates the EKS token **in-process** by presigning an STS `GetCallerIdentity` request, so the image doesn't need the `aws` CLI,
- reads the target endpoint and CA from the ConfigMap, instead of calling `DescribeCluster` across accounts,
- builds the Account 2 client **once** and refreshes the token through a cached token source,
- uses **leader election**, so only one of the two replicas acts,
- uses the GA `networking.istio.io/v1` API (GA since Istio 1.22).

```go
package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/oauth2"

	networkingv1 "istio.io/api/networking/v1"
	istiov1 "istio.io/client-go/pkg/apis/networking/v1"
	istioclient "istio.io/client-go/pkg/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/transport"
)

// eksTokenSource mints EKS bearer tokens from the pod's IRSA credentials.
// An EKS token is a presigned STS GetCallerIdentity URL that carries the
// target cluster name in the signed x-k8s-aws-id header.
type eksTokenSource struct {
	presign     *sts.PresignClient
	clusterName string
}

func (s *eksTokenSource) Token() (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := s.presign.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{},
		func(o *sts.PresignOptions) {
			o.ClientOptions = append(o.ClientOptions, sts.WithAPIOptions(
				smithyhttp.SetHeaderValue("x-k8s-aws-id", s.clusterName),
				smithyhttp.SetHeaderValue("X-Amz-Expires", "60"),
			))
		})
	if err != nil {
		return nil, fmt.Errorf("presign GetCallerIdentity: %w", err)
	}

	return &oauth2.Token{
		AccessToken: "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte(req.URL)),
		// EKS accepts a token for about 15 minutes; refresh well before that.
		Expiry: time.Now().Add(10 * time.Minute),
	}, nil
}

// newTargetClient builds the Account 2 Istio client once. The cached token
// source re-mints the EKS token only when it is about to expire.
func newTargetClient(ctx context.Context) (istioclient.Interface, error) {
	endpoint := os.Getenv("TARGET_CLUSTER_ENDPOINT")
	clusterName := os.Getenv("TARGET_CLUSTER_NAME")
	if endpoint == "" || clusterName == "" {
		return nil, fmt.Errorf("TARGET_CLUSTER_ENDPOINT and TARGET_CLUSTER_NAME must be set")
	}

	// Picks up AWS_ROLE_ARN / AWS_WEB_IDENTITY_TOKEN_FILE injected by the
	// EKS pod identity webhook, and refreshes the credentials automatically.
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}

	stsClient := sts.NewFromConfig(awsCfg)
	id, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, fmt.Errorf("IRSA credentials not working: %w", err)
	}
	log.Printf("authenticated to AWS as %s", *id.Arn)

	ts := &eksTokenSource{presign: sts.NewPresignClient(stsClient), clusterName: clusterName}

	restCfg := &rest.Config{
		Host:            endpoint,
		TLSClientConfig: rest.TLSClientConfig{CAFile: "/etc/target-cluster/ca.crt"},
		WrapTransport:   transport.TokenSourceWrapTransport(transport.NewCachedTokenSource(ts)),
	}
	return istioclient.NewForConfig(restCfg)
}

type controller struct {
	target istioclient.Interface
}

// ensureVirtualService creates a VirtualService in the Account 2 cluster.
func (c *controller) ensureVirtualService(ctx context.Context, namespace, name string, hosts []string, destination string) error {
	vs := &istiov1.VirtualService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: networkingv1.VirtualService{
			Hosts: hosts,
			Http: []*networkingv1.HTTPRoute{{
				Route: []*networkingv1.HTTPRouteDestination{{
					Destination: &networkingv1.Destination{
						Host: destination,
						Port: &networkingv1.PortSelector{Number: 80},
					},
				}},
			}},
		},
	}

	_, err := c.target.NetworkingV1().VirtualServices(namespace).Create(ctx, vs, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create VirtualService %s/%s: %w", namespace, name, err)
	}
	log.Printf("created VirtualService %s/%s in the Account 2 cluster", namespace, name)
	return nil
}

func main() {
	ctx := context.Background()

	// Local (Account 1) client, used only for leader election.
	localCfg, err := rest.InClusterConfig()
	if err != nil {
		log.Fatalf("in-cluster config: %v", err)
	}
	local, err := kubernetes.NewForConfig(localCfg)
	if err != nil {
		log.Fatalf("local client: %v", err)
	}

	target, err := newTargetClient(ctx)
	if err != nil {
		log.Fatalf("target client: %v", err)
	}
	c := &controller{target: target}

	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      "traffic-mgmt-controller",
			Namespace: os.Getenv("POD_NAMESPACE"),
		},
		Client:     local.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: os.Getenv("POD_NAME")},
	}

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            lock,
		ReleaseOnCancel: true,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				// A real controller would start its reconcile loop here.
				if err := c.ensureVirtualService(ctx, "production", "example-vs",
					[]string{"example-service"}, "example-service"); err != nil {
					log.Printf("reconcile failed: %v", err)
				}
				<-ctx.Done()
			},
			OnStoppedLeading: func() {
				log.Fatal("lost leadership, exiting")
			},
		},
	})
}
```

A real controller would use controller-runtime or informers instead of a one-shot create, but the authentication path is the same. If you'd rather not hand-roll the token, the [aws-iam-authenticator](https://github.com/kubernetes-sigs/aws-iam-authenticator) project's `pkg/token` package implements the same presigned-URL scheme.

### What Happens Step-by-Step

1. **Pod starts**: The EKS pod identity webhook has injected the projected token and `AWS_ROLE_ARN` / `AWS_WEB_IDENTITY_TOKEN_FILE`
2. **SDK exchanges the token**: aws-sdk-go-v2 calls `AssumeRoleWithWebIdentity`, which STS logs in **Account 1's CloudTrail**
3. **Credentials issued**: STS returns temporary credentials for `controller-role`. The SDK refreshes them before they expire
4. **EKS token**: The controller presigns `GetCallerIdentity` with the cluster name in `x-k8s-aws-id`
5. **API server auth**: Account 2's API server sends the presigned request to STS, which confirms the caller is `controller-role` in Account 1
6. **Identity mapping**: The access entry maps the role to user `cross-account-controller` in group `istio-managers`
7. **RBAC and admission**: The API server checks the namespaced Role, then the ValidatingAdmissionPolicy
8. **Resource created**: The VirtualService is created in the `production` namespace
9. **Audit**: The request is recorded in Account 2's EKS audit log (CloudWatch Logs), with `user.username` = `cross-account-controller`

---

## Troubleshooting & Debugging

### Common Issues and Solutions

| Problem | Cause | Solution |
|---------|-------|----------|
| `AccessDenied: Not authorized to perform sts:AssumeRoleWithWebIdentity` | Trust policy `sub`/`aud` doesn't match the ServiceAccount, or the annotation names the wrong role | Compare the ServiceAccount namespace/name and the annotation's role ARN with the trust policy |
| `error: You must be logged in to the server (Unauthorized)` | No access entry (or `aws-auth` mapping) for the role, wrong cluster name in `x-k8s-aws-id`, or token expired | Check `aws eks list-access-entries` in Account 2, and that `TARGET_CLUSTER_NAME` is the cluster's *name* |
| Connection timeout to the API endpoint | No network path from Account 1 to Account 2's endpoint | Check peering/TGW routes and the cluster security group (private), or `publicAccessCidrs` (public) |
| `Forbidden: ... cannot create resource "virtualservices"` | Group not bound in that namespace | Check the access entry's `kubernetesGroups` and the RoleBinding in the target namespace |
| `denied request: ValidatingAdmissionPolicy ...` | The VirtualService binds to a gateway | Expected: the policy limits this user to mesh-internal routes |

### Debugging Commands

**Verify IRSA is working.** The controller image doesn't contain the AWS CLI, so run a short-lived debug pod with the same ServiceAccount:

```bash
# In Account 1's cluster
kubectl run irsa-debug -n default --rm -it --restart=Never \
  --image=amazon/aws-cli \
  --overrides='{"spec":{"serviceAccountName":"controller-sa"}}' \
  -- sts get-caller-identity
# Should show arn:aws:sts::<ACCOUNT_ID_1>:assumed-role/controller-role/...
```

**Inspect the projected token's claims** without printing the token itself (it's a live bearer credential, so keep it out of terminals and logs):

```bash
kubectl exec -n default deploy/traffic-mgmt-controller -- \
  cat /var/run/secrets/eks.amazonaws.com/serviceaccount/token \
  | jq -R 'split(".")[1] | gsub("-";"+") | gsub("_";"/")
           | . + ("=" * ((4 - length % 4) % 4)) | @base64d | fromjson
           | {iss, sub, aud, exp}'
```

This needs `cat` in the controller image; distroless images don't have it. In that case, check `sub` and `aud` against the trust policy instead.

**Check the identity mapping and permissions** (in Account 2):

```bash
aws eks describe-access-entry --cluster-name "$CLUSTER_2" --region "$REGION" \
  --principal-arn "arn:aws:iam::${ACCOUNT_ID_1}:role/${ROLE_NAME}"

# Impersonate the mapped user AND its group, in the target namespace
kubectl auth can-i create virtualservices.networking.istio.io \
  --as=cross-account-controller --as-group=istio-managers -n production
# Should return 'yes'

kubectl auth can-i create authorizationpolicies.security.istio.io \
  --as=cross-account-controller --as-group=istio-managers -n istio-system
# Should return 'no'
```

**Audit the credential exchange** (Account 1 CloudTrail):

```bash
aws cloudtrail lookup-events --region "$REGION" \
  --lookup-attributes AttributeKey=EventName,AttributeValue=AssumeRoleWithWebIdentity \
  --max-items 10
```

**Audit what the controller did in the cluster** (Account 2, EKS audit log via CloudWatch Logs Insights):

```bash
QUERY_ID=$(aws logs start-query --region "$REGION" \
  --log-group-name "/aws/eks/${CLUSTER_2}/cluster" \
  --start-time $(( $(date +%s) - 3600 )) --end-time $(date +%s) \
  --query-string 'fields @timestamp, verb, objectRef.resource, objectRef.namespace, objectRef.name, responseStatus.code
    | filter user.username = "cross-account-controller"
    | sort @timestamp desc
    | limit 50' \
  --query queryId --output text)

aws logs get-query-results --region "$REGION" --query-id "$QUERY_ID"
```

**Check controller logs**:

```bash
kubectl logs -n default -l app=traffic-mgmt-controller --prefix
# Only the current leader logs reconcile activity
```

---

## Security Best Practices

### 1. Least Privilege RBAC

Scope with **Role + RoleBinding per namespace**, as in Step 5. RBAC rules have no namespace selector field: a `ClusterRole` bound with a `ClusterRoleBinding` applies to every namespace, so namespace scoping always means a namespaced RoleBinding.

If the controller only needs to *read* DestinationRules in a namespace, give it a separate read-only Role there:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: istio-destinationrule-reader
  namespace: production
rules:
# Read-only: no create, update, patch or delete
- apiGroups: ["networking.istio.io"]
  resources: ["destinationrules"]
  verbs: ["get", "list", "watch"]
```

Grant `delete` only if the controller really garbage-collects what it creates, and never grant `deletecollection` or `escalate`/`bind` on RBAC.

### 2. Keep Security APIs Out of Reach

Don't give a cross-account identity write access to `security.istio.io` resources, Gateways, ServiceEntries, or anything in `istio-system`. If a controller really needs one of these, give it its own identity, its own narrowly scoped Role, and an admission policy that constrains what it can write.

### 3. Audit Both Sides

- **Account 1 CloudTrail**: `AssumeRoleWithWebIdentity` for `controller-role` shows when credentials were issued and to which ServiceAccount.
- **Account 2 EKS audit log**: every Kubernetes API call by `cross-account-controller`. Set up a CloudWatch metric filter or alarm on denied requests (`responseStatus.code` 403) from that user: a spike means it is trying to do something it shouldn't.

### 4. Restrict the Network Path

Prefer a private endpoint reached over peering or a Transit Gateway, with the security group open only to the controller's source CIDRs. If you use the public endpoint, set `publicAccessCidrs`.

---

## Limitations & When NOT to Use This Approach

### When This Works Well
- ✅ Cross-account access from a pod to an EKS cluster
- ✅ You want short-lived, automatically refreshed credentials
- ✅ You want per-namespace RBAC for the remote identity
- ✅ You can enable EKS audit logging in the target account

### When to Consider Alternatives
- ❌ **The target isn't EKS**: The access entry and token scheme are EKS features. For other Kubernetes distributions, authenticate with the target cluster's own mechanism (for example OIDC).
- ❌ **Many target clusters**: Managing an access entry per cluster per controller gets heavy. A GitOps model, where each cluster pulls its own config, may fit better than a central controller that pushes.
- ❌ **Cross-provider clouds**: IRSA is AWS-specific. On GKE use Workload Identity Federation; on AKS use Microsoft Entra Workload ID.

Two things that are *not* limitations:

- **IRSA isn't EKS-only on the source side.** A self-managed cluster can use it with the [Amazon EKS pod identity webhook](https://github.com/aws/amazon-eks-pod-identity-webhook) and a publicly reachable OIDC issuer for its ServiceAccount tokens.
- **Long-running controllers don't need static keys.** The AWS SDKs refresh web-identity credentials automatically, and the kubelet rotates the projected token.

---

## Summary: The Complete Picture

**Account 1 (Controller)**
- ✓ IAM OIDC provider for the cluster
- ✓ `controller-role` trusts only `default/controller-sa`
- ✓ ServiceAccount annotation; the webhook injects the token and env vars
- ✓ Target endpoint and CA as config, not a cross-account `DescribeCluster`
- ✓ Leader election, a cached client, and in-process EKS tokens

**Account 2 (Istio)**
- ✓ EKS access entry maps `controller-role` to `cross-account-controller` / `istio-managers`
- ✓ Namespaced Roles for VirtualServices and DestinationRules only
- ✓ No access to security APIs, Gateways, ServiceEntries or `istio-system`
- ✓ Optional ValidatingAdmissionPolicy to constrain what the controller writes
- ✓ EKS audit logging enabled

**Security Model**
- ✓ No long-lived credentials
- ✓ Temporary, automatically refreshed credentials
- ✓ Defense in depth: IAM trust policy + access entry + RBAC + admission policy
- ✓ Audit trail split across Account 1 CloudTrail and Account 2's EKS audit log
- ✓ No cross-account `AssumeRole` chain for Kubernetes access

---

## Related Posts
- *[Tamper Detection at the Istio Gateway Layer](/blog/tamper-detection-istio-gateway/)*
- *[HMAC in Istio: Series 1/2 - Understanding HMAC and mTLS](/blog/hmac-in-istio-part-1/)*
- *[Using Custom JWT Claims for Authorization in Istio Gateway](/blog/custom-claims-authorization-istio/)*
