package secrets

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"k8s.io/client-go/kubernetes"
)

// Secret key constants for Kubernetes CSI
const (
	// LUKS Passphrase Management
	SecretNamespaceKey   = "csi.storage.k8s.io/node-stage-secret-namespace"
	SecretNameKey        = "csi.storage.k8s.io/node-stage-secret-name"
	PassphraseKeyParam   = "passphraseKey"
	DefaultPassphraseKey = "passphrase"

	// PassphraseEnvVar lets the node plugin take the LUKS passphrase from its
	// environment (e.g. injected by a Vault webhook) instead of a Kubernetes
	// secret. Used whenever a volume has no node-stage secret reference.
	PassphraseEnvVar = "LUKS_PASSPHRASE"

	// S3 Secret Reference (in StorageClass parameters)
	// All S3 configuration is stored in a single secret
	S3SecretName      = "s3-secret-name"
	S3SecretNamespace = "s3-secret-namespace"

	// S3 Secret Keys (within the secret data)
	S3AccessKeyIDKey     = "s3-access-key-id"
	S3SecretAccessKeyKey = "s3-secret-access-key"
	S3BucketKey          = "s3-bucket"
	S3RegionKey          = "s3-region"
	S3EndpointKey        = "s3-endpoint"
	S3ForcePathStyleKey  = "s3-force-path-style"
)

// inlineVaultRef matches bank-vaults inline references: ${vault:...},
// ${>vault:...}, ${>>vault:...} (same prefix as its inlineMutationRegex).
var inlineVaultRef = regexp.MustCompile(`\$\{>{0,2}vault:`)

// envPassphrase is set by LoadEnvPassphrase and used for volumes that have
// no node-stage secret reference.
var envPassphrase string

// LoadEnvPassphrase reads PassphraseEnvVar and removes it from the environment
// so child processes (cryptsetup, mount, ...) do not inherit it. It returns ""
// if the variable is unset, and an error if it still holds a Vault reference
// that no webhook resolved: using that as the key would silently encrypt
// volumes with it.
func LoadEnvPassphrase() (string, error) {
	p := os.Getenv(PassphraseEnvVar)
	if err := os.Unsetenv(PassphraseEnvVar); err != nil {
		return "", err
	}
	if strings.HasPrefix(p, "vault:") || strings.HasPrefix(p, ">>vault:") || inlineVaultRef.MatchString(p) {
		return "", fmt.Errorf("%s holds an unresolved Vault reference: is the injection webhook mutating this pod?",
			PassphraseEnvVar)
	}
	envPassphrase = p
	return p, nil
}

// VolumeSecrets holds all secrets needed for volume operations
type VolumeSecrets struct {
	// LUKS encryption
	Passphrase    string
	PassphraseKey string // The key name used to retrieve passphrase

	// S3 configuration (optional, only for S3 backend)
	// All S3 config is stored in a single secret
	S3Bucket          string
	S3Region          string
	S3Endpoint        string
	S3ForcePathStyle  bool
	S3AccessKeyID     string
	S3SecretAccessKey string

	// Metadata for tracking
	LUKSSecretName      string
	LUKSSecretNamespace string
	S3SecretName        string
	S3SecretNamespace   string
}

// SecretReference identifies a Kubernetes secret
type SecretReference struct {
	Name      string
	Namespace string
}

// SecretsManager handles fetching secrets from Kubernetes
type SecretsManager struct {
	clientset kubernetes.Interface
}

// NewSecretsManager creates a new SecretsManager instance
func NewSecretsManager(clientset kubernetes.Interface) *SecretsManager {
	return &SecretsManager{
		clientset: clientset,
	}
}

// S3ConfigFromSecrets extracts S3 configuration from a CSI secrets map
// This is used when secrets are passed directly by the CSI provisioner (e.g., DeleteVolume)
func S3ConfigFromSecrets(secretData map[string]string) *S3Credentials {
	if secretData == nil {
		return nil
	}

	// Check for bucket - if not present, this isn't an S3 volume
	bucket := secretData[S3BucketKey]
	if bucket == "" {
		return nil
	}

	accessKeyID := secretData[S3AccessKeyIDKey]
	secretAccessKey := secretData[S3SecretAccessKeyKey]

	// Both credentials are required
	if accessKeyID == "" || secretAccessKey == "" {
		return nil
	}

	return &S3Credentials{
		Bucket:          bucket,
		Region:          secretData[S3RegionKey],
		Endpoint:        secretData[S3EndpointKey],
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
	}
}

// S3Credentials holds S3 connection credentials extracted from secrets
type S3Credentials struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
}