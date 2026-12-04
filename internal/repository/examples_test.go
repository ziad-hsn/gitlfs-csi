package repository_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ziad-hsn/gitlfs-csi/internal/repository"
	"github.com/ziad-hsn/gitlfs-csi/internal/repository/repositorytest"
)

// The example in the README is applied as it is written: the API server accepts both objects,
// and the driver finds the repository and its credentials through them.
func TestExampleRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), repository.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../examples/lfsrepository.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The example puts the Secret into the namespace the chart installs the driver in.
	const namespace = "gitlfs-csi"
	repositorytest.EnsureNamespace(t, namespace)
	documents := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	decode := serializer.NewCodecFactory(scheme).UniversalDeserializer().Decode
	created := 0
	for {
		var raw runtime.RawExtension
		if err := documents.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		obj, _, err := decode(raw.Raw, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		repositorytest.Create(t, obj.(client.Object))
		created++
	}
	if created != 2 {
		t.Fatalf("the example holds %d objects, want a Secret and an LFSRepository", created)
	}

	got, err := repository.NewReader(repositorytest.Client(t), namespace).Get(testCtx(t), "models")
	if err != nil {
		t.Fatal(err)
	}
	if got.GitCredentials.Username != "reader" || got.LFSCredentials.Username != "reader" || !got.Spec.AllowsNamespace("default") {
		t.Fatalf("the example resolves to %+v", got.Spec)
	}
}
