package project

// e2b_template_base.go — what a template build starts FROM: a public image, a private image with the caller's registry
// credentials (fromImageRegistry), a built-in template, or one of the project's own templates (fromTemplate). The build
// pod's `base` init container pulls it; a credential is only ever mounted there (never into kaniko, where the caller's
// RUN steps execute).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/distribution/reference"
	"regexp"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// fromRegistry is E2B's FromImageRegistry (discriminated by type: registry | aws | gcp).
type fromRegistry struct {
	Type               string `json:"type"`
	Username           string `json:"username"`
	Password           string `json:"password"`
	AwsAccessKeyID     string `json:"awsAccessKeyId"`
	AwsSecretAccessKey string `json:"awsSecretAccessKey"`
	AwsRegion          string `json:"awsRegion"`
	ServiceAccountJSON string `json:"serviceAccountJson"`
}

// buildBase is the resolved base of a build.
type buildBase struct {
	Ref              string
	Auth             sandbox.BaseAuth
	DockerConfig     []byte         // for BaseAuthUser
	Parent           *templateBuild // what the child inherits (a built-in or a project template)
	ParentTemplateID string
}

func (b *buildBase) render(steps []sandbox.BuildStep) (*sandbox.BuildResult, error) {
	workdir := ""
	if b.Parent != nil {
		workdir = b.Parent.Workdir
	}
	return sandbox.RenderDockerfile(b.Ref, workdir, steps)
}

const dockerHubAuthKey = "https://index.docker.io/v1/"

var (
	awsRegionRe = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)
	ecrHostRe   = regexp.MustCompile(`^\d{12}\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com$`)
)

// errBase is a 400 for the build request.
func errBase(format string, a ...any) error {
	return fmt.Errorf("%w: %s", sandbox.ErrBadBuild, fmt.Sprintf(format, a...))
}

// imageRepoName is the repository part of a ref without host and tag ("acme/app" of "ghcr.io/acme/app:1"). Hosts and
// tags may contain uppercase; repository names may not.
func imageRepoName(ref string) string {
	if h := registryHost(ref); h != "" {
		ref = strings.TrimPrefix(ref, h+"/")
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// registryHost is the registry of an image ref, as docker config keys it ("" for Docker Hub).
func registryHost(ref string) string {
	first, _, found := strings.Cut(ref, "/")
	if !found || !(strings.ContainsAny(first, ".:") || first == "localhost") {
		return ""
	}
	return first
}

// ecrToken exchanges static AWS keys for an ECR registry token (base64 "AWS:<password>", valid
// 12 h): only the token reaches the cluster, never the keys. A variable for tests.
var ecrToken = func(ctx context.Context, keyID, secret, region string) (string, error) {
	cl := ecr.New(ecr.Options{Region: region, Credentials: credentials.NewStaticCredentialsProvider(keyID, secret, "")})
	out, err := cl.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return "", err
	}
	if len(out.AuthorizationData) == 0 || out.AuthorizationData[0].AuthorizationToken == nil {
		return "", errors.New("ECR returned no authorization token")
	}
	return *out.AuthorizationData[0].AuthorizationToken, nil
}

func parseCallerImage(image string) (reference.Named, error) {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return nil, errBase("fromImage must be a valid OCI image reference with a lowercase repository name (no URL scheme or credentials)")
	}
	namespace, _, _ := strings.Cut(reference.Path(ref), "/")
	if namespace == "t" {
		return nil, errBase("the managed template registry namespace is reserved: use fromTemplate for an owned template")
	}
	return ref, nil
}

// registryDockerConfig turns fromImageRegistry into a dockerconfigjson for image's registry.
func registryDockerConfig(cfg sandbox.Config, image string, r *fromRegistry) ([]byte, error) {
	return registryDockerConfigContext(context.Background(), cfg, image, r)
}
func registryDockerConfigContext(ctx context.Context, cfg sandbox.Config, image string, r *fromRegistry) ([]byte, error) {
	if _, err := parseCallerImage(image); err != nil {
		return nil, err
	}
	host := registryHost(image)

	var auth string
	switch r.Type {
	case "registry":
		if r.Username == "" || r.Password == "" {
			return nil, errBase("fromImageRegistry: username and password are required")
		}
		auth = base64.StdEncoding.EncodeToString([]byte(r.Username + ":" + r.Password))
	case "gcp":
		if strings.TrimSpace(r.ServiceAccountJSON) == "" || !json.Valid([]byte(r.ServiceAccountJSON)) {
			return nil, errBase("fromImageRegistry: serviceAccountJson must be the service account key JSON")
		}
		auth = base64.StdEncoding.EncodeToString([]byte("_json_key:" + r.ServiceAccountJSON))
	case "aws":
		if r.AwsAccessKeyID == "" || r.AwsSecretAccessKey == "" || !awsRegionRe.MatchString(r.AwsRegion) {
			return nil, errBase("fromImageRegistry: awsAccessKeyId, awsSecretAccessKey and a valid awsRegion are required")
		}
		match := ecrHostRe.FindStringSubmatch(host)
		if match == nil || match[1] != r.AwsRegion {
			return nil, errBase("fromImageRegistry: AWS registry host must match awsRegion")
		}
		tokenCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		token, err := ecrToken(tokenCtx, r.AwsAccessKeyID, r.AwsSecretAccessKey, r.AwsRegion)
		cancel()
		if err != nil {
			return nil, errBase("fromImageRegistry: could not get an ECR token with these credentials")
		}
		auth = token
	default:
		return nil, errBase("fromImageRegistry: type must be registry, aws or gcp")
	}
	key := host
	switch key {
	case "", "docker.io", "index.docker.io":
		key = dockerHubAuthKey // the key crane (ggcr) looks Docker Hub up under
	}
	return json.Marshal(map[string]any{"auths": map[string]any{key: map[string]string{"auth": auth}}})
}

// resolveBase decides what a build starts from. Exactly one of fromImage / fromTemplate (none = the default base). With
// fromTemplate, fromImageRegistry is ignored, as in E2B. An image on the sandbox registry (a built-in, or the project's
// own template) is pulled with the project's build account, which reads library/** and t/<project>/** only.
func (h *Handler) resolveBase(ctx context.Context, c *e2bCaller, fromImage, fromTemplate string, rawRegistry json.RawMessage) (*buildBase, error) {
	if fromImage != "" && fromTemplate != "" {
		return nil, errBase("set either fromImage or fromTemplate, not both")
	}
	cfg := c.ss.Config()
	noRegistry := len(rawRegistry) == 0 || string(rawRegistry) == "null"
	if cfg.Import.Managed && !noRegistry {
		return nil, errBase("managed builds do not accept registry credentials")
	}
	onRegistry := func(ref string) sandbox.BaseAuth {
		own := registryHost(strings.TrimRight(cfg.TemplateRegistry, "/") + "/x")
		if own != "" && registryHost(ref) == own {
			return sandbox.BaseAuthRegistry
		}
		return sandbox.BaseAuthNone
	}
	builtin := func(bt sandbox.Template) (*buildBase, error) {
		if cfg.Import.Managed && !managedBuiltin(cfg, bt) {
			return nil, errBase("managed builds require a public built-in pinned by digest")
		}
		// A child of a built-in keeps its runtime settings, like a child of a project template.
		return &buildBase{Ref: bt.Image, Auth: onRegistry(bt.Image),
			Parent: &templateBuild{StartCmd: bt.Start(), ReadyCmd: bt.ReadyCmd, User: bt.User, Workdir: bt.Workdir, StartAsRoot: bt.StartAsRoot}}, nil
	}
	if fromTemplate != "" {
		if bt, ok := cfg.Templates[fromTemplate]; ok {
			return builtin(bt)
		}
		name, tag := splitNameTag(fromTemplate)
		t, err := h.loadTemplate(ctx, c.templates(), name)
		if err != nil {
			return nil, err
		}
		if t == nil || t.Internal || t.Deleting {
			return nil, errBase("%s", h.unknownTemplate(ctx, c, fromTemplate))
		}
		var bl *templateBuild
		if tag == "" || tag == "default" {
			bl = t.defaultBuild()
		} else if id, ok := t.Tags[tag]; ok {
			bl = t.build(id)
		}
		own := strings.TrimRight(cfg.TemplateRegistry, "/") + "/" + c.proj.ID + "/"
		if bl == nil || buildPinSDKStatus(bl) != sandbox.BuildReady || !strings.HasPrefix(bl.Image, own) {
			return nil, errBase("template '%s' has no ready build", fromTemplate)
		}
		if cfg.Import.Managed {
			if inPlace, err := cfg.ImportPolicy().Source(bl.Image, c.proj.ID); err != nil || !inPlace {
				return nil, errBase("a ready project image pinned by digest is required")
			}
		}
		return &buildBase{Ref: bl.Image, Auth: sandbox.BaseAuthRegistry, Parent: bl, ParentTemplateID: t.ID}, nil
	}
	// No base given, or E2B's own base image (what the SDK's Template() / from_base_image() sends): the location's
	// "base" template, which is that image plus the ProxCloud conventions.
	if fromImage == "" || fromImage == defaultBaseImage || fromImage == "e2bdev/base" {
		if bt, ok := cfg.Templates["base"]; ok && noRegistry {
			return builtin(bt)
		}
	}
	if cfg.Import.Managed {
		return nil, errBase("use a pinned built-in or a ready project template with fromTemplate; arbitrary images are not allowed")
	}
	if fromImage == "" {
		fromImage = defaultBaseImage
	}
	// Repository names are lowercase (OCI distribution spec): reject now, not in the build pod.

	if _, err := parseCallerImage(fromImage); err != nil {
		return nil, err
	}
	if noRegistry {

		return &buildBase{Ref: fromImage}, nil
	}
	var r fromRegistry
	if err := json.Unmarshal(rawRegistry, &r); err != nil {
		return nil, errBase("fromImageRegistry is not valid: %v", err)
	}
	dc, err := registryDockerConfigContext(ctx, cfg, fromImage, &r)
	if err != nil {
		return nil, err
	}
	return &buildBase{Ref: fromImage, Auth: sandbox.BaseAuthUser, DockerConfig: dc}, nil
}

// inheritFromParent fills what a child keeps from its parent (E2B semantics): user and workdir unless the child's
// steps set them, and the start/ready pair unless the child sets either. CPU and memory are the child's own.
func inheritFromParent(bl *templateBuild, parent *templateBuild, childStart, childReady string) {
	if parent == nil {
		return
	}
	if bl.User == "" {
		bl.User = parent.User
	}
	if bl.Workdir == "" {
		bl.Workdir = parent.Workdir
	}
	if childStart == "" && childReady == "" {
		bl.StartCmd, bl.ReadyCmd, bl.StartAsRoot = parent.StartCmd, parent.ReadyCmd, parent.StartAsRoot
	}
}

func managedBuiltin(cfg sandbox.Config, bt sandbox.Template) bool {
	_, digest, ok := strings.Cut(bt.Image, "@")
	if !ok || !digestRe.MatchString(digest) {
		return false
	}
	host, _, _ := strings.Cut(cfg.TemplateRegistry, "/")
	if registryHost(bt.Image) == host {
		return false
	}
	_, err := parseCallerImage(bt.Image)
	return err == nil
}
