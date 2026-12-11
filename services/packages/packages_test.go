// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	packages_model "gitea.dev/models/packages"
	repo_model "gitea.dev/models/repo"
	unit_model "gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	packages_module "gitea.dev/modules/packages"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

func TestCreatePackageAndAddFileRestoresMissingBlobFile(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	uploadPackage := func(t *testing.T, user *user_model.User, name, filename string, data []byte) (*packages_model.PackageFile, error) {
		buf, err := packages_module.CreateHashedBufferFromReader(bytes.NewReader(data))
		require.NoError(t, err)
		_, pf, err := CreatePackageAndAddFile(t.Context(),
			&PackageCreationInfo{
				Owner:            user,
				PackageType:      packages_model.TypeNuGet,
				Name:             name,
				Version:          "1.0.0",
				SemverCompatible: true,
				Creator:          user,
			},
			&PackageFileCreationInfo{
				Filename: filename,
				Creator:  user,
				Data:     buf,
				IsLead:   true,
			})
		return pf, err
	}

	// This test data is from https://github.com/go-gitea/gitea/issues/39215, it doesn't really matter, actually.
	// The key point is that if the blob object is missing in the content storage, it must be restored when uploaded again.
	pkgData := test.WriteZipArchive(map[string]string{
		"package.nuspec":         "<package><metadata><id>nuget.repro</id><version>1.0.0</version></metadata></package>",
		"lib/netstandard2.0/_._": "",
	}).Bytes()
	pkgDataSum := sha256.Sum256(pkgData)
	key := packages_module.BlobHash256Key(hex.EncodeToString(pkgDataSum[:]))
	contentStore := packages_module.NewContentStore()

	// The initial upload writes the blob row and its file
	pf1, err := uploadPackage(t, user, "nuget.repro", "nuget.repro.1.0.0.nupkg", pkgData)
	require.NoError(t, err)
	sz, err := contentStore.OptionalSize(key)
	assert.NoError(t, err)
	assert.EqualValues(t, len(pkgData), sz.ValueOrDefault(-1))

	// Simulate the storage inconsistency: the blob row survives but its file is missing
	require.NoError(t, contentStore.Delete(key))
	sz, err = contentStore.OptionalSize(key)
	assert.NoError(t, err)
	assert.EqualValues(t, -1, sz.ValueOrDefault(-1))

	// Publishing a package with identical content must restore the blob file
	pf2, err := uploadPackage(t, user, "nuget.repro-copy", "nuget.repro-copy.1.0.0.nupkg", pkgData)
	require.NoError(t, err)
	sz, err = contentStore.OptionalSize(key)
	assert.NoError(t, err)
	assert.EqualValues(t, len(pkgData), sz.ValueOrDefault(-1))

	// The blob file must be present and both packages must be downloadable
	for _, pf := range []*packages_model.PackageFile{pf1, pf2} {
		s, _, _, err := OpenFileForDownload(t.Context(), pf, http.MethodGet)
		require.NoError(t, err)
		respData, err := io.ReadAll(s)
		require.NoError(t, err)
		assert.NoError(t, s.Close())
		assert.Equal(t, pkgData, respData)
	}
}

func TestUnlinkFromRepositoryRequiresTargetRepoAdmin(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	repo := &repo_model.Repository{OwnerID: 3, OwnerName: "org3", Name: "package-repo", LowerName: "package-repo", IsPrivate: true}
	require.NoError(t, db.Insert(t.Context(), repo))
	require.NoError(t, db.Insert(t.Context(),
		&repo_model.RepoUnit{RepoID: repo.ID, Type: unit_model.TypeCode},
		&repo_model.RepoUnit{RepoID: repo.ID, Type: unit_model.TypePackages},
		&organization.TeamRepo{OrgID: repo.OwnerID, TeamID: 14, RepoID: repo.ID},
	))
	pkg := &packages_model.Package{OwnerID: repo.OwnerID, RepoID: repo.ID, Type: packages_model.TypeGeneric, Name: "package", LowerName: "package"}
	require.NoError(t, db.Insert(t.Context(), pkg))
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 28})

	assert.Error(t, UnlinkFromRepository(t.Context(), pkg, doer))
	assert.Equal(t, repo.ID, unittest.AssertExistsAndLoadBean(t, &packages_model.Package{ID: pkg.ID}).RepoID)

	require.NoError(t, db.Insert(t.Context(), &organization.TeamRepo{OrgID: repo.OwnerID, TeamID: 12, RepoID: repo.ID}))
	require.NoError(t, UnlinkFromRepository(t.Context(), pkg, doer))
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &packages_model.Package{ID: pkg.ID}).RepoID)
}

// probingStorage runs probe whenever content is saved
type probingStorage struct {
	storage.ObjectStorage
	probe func()
}

func (s *probingStorage) Save(path string, r io.Reader, size int64) (int64, error) {
	s.probe()
	return s.ObjectStorage.Save(path, r, size)
}

func uploadTestPackage(ctx context.Context, user *user_model.User, name, version string, data []byte) (*packages_model.PackageFile, error) {
	buf, err := packages_module.CreateHashedBufferFromReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer buf.Close()
	_, pf, err := CreatePackageAndAddFile(ctx,
		&PackageCreationInfo{
			PackageInfo: PackageInfo{Owner: user, PackageType: packages_model.TypeGeneric, Name: name, Version: version},
			Creator:     user,
		},
		&PackageFileCreationInfo{
			PackageFileInfo: PackageFileInfo{Filename: name + ".bin"},
			Creator:         user,
			Data:            buf,
			IsLead:          true,
		})
	return pf, err
}

// Storing a file's content can take minutes on a slow content store. It must not happen inside
// the upload's database transaction: on SQLite that transaction holds the database's only write
// lock, and every other write would fail or wait until the upload completes.
func TestUploadStoresContentOutsideTransaction(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	probes := 0
	defer test.MockVariableValue(&storage.Packages, storage.ObjectStorage(&probingStorage{
		ObjectStorage: storage.Packages,
		probe: func() {
			probes++
			// Another writer, as another request would be, while the content is being stored
			done := make(chan error, 1)
			go func() {
				done <- db.Insert(context.Background(), &packages_model.PackageProperty{
					RefType: packages_model.PropertyTypeFile,
					RefID:   1_000_000 + int64(probes),
					Name:    "probe",
				})
			}()
			select {
			case err := <-done:
				assert.NoError(t, err, "another write failed while package content was being stored")
			case <-time.After(10 * time.Second):
				assert.Fail(t, "another write was blocked while package content was being stored")
			}
		},
	}))()

	_, err := uploadTestPackage(t.Context(), user, "outside-tx", "1.0.0", []byte("content stored outside the transaction"))
	require.NoError(t, err)
	assert.Equal(t, 1, probes)
}

func TestFailedUploadRemovesStoredContent(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	contentStore := packages_module.NewContentStore()
	keyOf := func(data []byte) packages_module.BlobHash256Key {
		sum := sha256.Sum256(data)
		return packages_module.BlobHash256Key(hex.EncodeToString(sum[:]))
	}

	first := []byte("the first upload of this version")
	_, err := uploadTestPackage(t.Context(), user, "failed-upload", "1.0.0", first)
	require.NoError(t, err)

	// The same version again fails (CreatePackageAndAddFile doesn't allow duplicates) after
	// its content was stored: the content must not stay behind
	second := []byte("a second upload of the same version")
	_, err = uploadTestPackage(t.Context(), user, "failed-upload", "1.0.0", second)
	require.ErrorIs(t, err, packages_model.ErrDuplicatePackageVersion)
	sz, err := contentStore.OptionalSize(keyOf(second))
	require.NoError(t, err)
	assert.False(t, sz.Has(), "content of the failed upload is still in the content store")

	// Content a blob in the database refers to stays, even when an upload of it fails
	_, err = uploadTestPackage(t.Context(), user, "failed-upload", "1.0.0", first)
	require.ErrorIs(t, err, packages_model.ErrDuplicatePackageVersion)
	sz, err = contentStore.OptionalSize(keyOf(first))
	require.NoError(t, err)
	assert.EqualValues(t, len(first), sz.ValueOrDefault(-1))
}
