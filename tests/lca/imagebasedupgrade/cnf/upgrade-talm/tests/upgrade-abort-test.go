package upgrade_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ibguv1alpha1 "github.com/openshift-kni/cluster-group-upgrades-operator/pkg/api/imagebasedgroupupgrades/v1alpha1"
	lcabcv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	lcav1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/cgu"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/configmap"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/lca"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/ocm"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/reportxml"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfclusterinfo"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfhelper"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/internal/cnfinittools"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/lca/imagebasedupgrade/cnf/upgrade-talm/internal/tsparams"
	goclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/kyaml/kio"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

const nonexistentNamespace = "ibu-69055-nonexistent-namespace"

var _ = Describe(
	"Validating abort at IBU upgrade stage",
	Label(tsparams.LabelUpgradeAbortFlow), func() {
		BeforeEach(func() {
			By("Ensuring the spoke IBU is Idle and ready for Prep")

			Expect(cnfhelper.EnsureSpokeReadyForNextIbgu()).To(Succeed(),
				"spoke IBU was not Idle with Prep in validNextStages before upgrade abort")

			By("Fetching target sno cluster name")

			err := cnfclusterinfo.PreUpgradeClusterInfo.SaveClusterInfo()
			Expect(err).ToNot(HaveOccurred(), "Failed to extract target sno cluster name")

			tsparams.TargetSnoClusterName = cnfclusterinfo.PreUpgradeClusterInfo.Name
		})

		AfterEach(func() {
			deleteIbgusAndRecoverIfFailed()
		})

		// 69055 - Aborts an upgrade at IBU upgrade stage, before pivot.
		// A second Abort IBGU is required: the CRD does not allow appending
		// Abort after Prep+Upgrade. Delete the original IBGU before Abort
		// so the failed rollout cannot re-apply Upgrade during recovery.
		It("Aborts an upgrade at IBU upgrade stage", reportxml.ID("69055"), func() {
			By("Creating Prep-only IBGU")
			prepIbgu, err := cnfhelper.NewIbgu(tsparams.IbguName).
				WithPlan([]string{ibguv1alpha1.Prep}, 20, 20).
				Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create IBGU")

			By("Waiting until spoke IBU Prep completes")
			Expect(cnfhelper.WaitForSpokeIBU(cnfhelper.SpokePrepCompleted, 20*time.Minute)).To(Succeed(),
				"Prep did not complete on the spoke IBU")

			By("Waiting until hub Prep IBGU completes")
			Expect(cnfhelper.WaitForIbgu(prepIbgu, cnfhelper.IbguCompleted, 10*time.Minute)).To(Succeed(),
				"Prep IBGU did not complete")

			By("Waiting until Prep ManifestWorks are removed")
			Expect(cnfhelper.WaitForPrepManifestWorksDeleted(prepIbgu, 2*time.Minute)).To(Succeed(),
				"Prep ManifestWorks were not removed")

			By("Injecting a backup fault on the spoke")
			if cnfinittools.CNFConfig.IbguUseBackupContent {
				Expect(cnfinittools.TargetSNOAPIClient.AttachScheme(lcabcv1.AddToScheme)).To(Succeed())

				backupContent := &lcabcv1.BackupContent{}
				err := cnfinittools.TargetSNOAPIClient.Get(context.TODO(),
					goclient.ObjectKey{
						Name:      "target-logging",
						Namespace: lcav1.DefaultNamespace,
					}, backupContent)
				Expect(err).ToNot(HaveOccurred(), "Failed to fetch spoke BackupContent")

				originalBackupContent := backupContent.DeepCopy()

				DeferCleanup(func() {
					current := &lcabcv1.BackupContent{}
					err := cnfinittools.TargetSNOAPIClient.Get(context.TODO(),
						goclient.ObjectKey{
							Name:      originalBackupContent.Name,
							Namespace: originalBackupContent.Namespace,
						}, current)
					Expect(err).ToNot(HaveOccurred())

					current.Spec = originalBackupContent.Spec
					err = cnfinittools.TargetSNOAPIClient.Update(context.TODO(), current)
					Expect(err).ToNot(HaveOccurred(), "Failed to restore BackupContent")
				})

				backupContent.Spec.Namespaces = append(backupContent.Spec.Namespaces, nonexistentNamespace)

				err = cnfinittools.TargetSNOAPIClient.Update(context.TODO(), backupContent)
				Expect(err).ToNot(HaveOccurred(), "Failed to update spoke BackupContent")
			} else {
				oadpConfigMap, err := configmap.Pull(
					cnfinittools.TargetSNOAPIClient,
					cnfinittools.CNFConfig.IbguOadpCmName,
					cnfinittools.CNFConfig.IbguOadpCmNamespace,
				)
				Expect(err).ToNot(HaveOccurred(), "Failed to fetch spoke OADP ConfigMap")
				Expect(oadpConfigMap).ToNot(BeNil())

				originalConfigMap := oadpConfigMap.Object.DeepCopy()

				DeferCleanup(func() {
					current, err := configmap.Pull(cnfinittools.TargetSNOAPIClient,
						originalConfigMap.Name, originalConfigMap.Namespace)
					Expect(err).ToNot(HaveOccurred())

					current.Definition.Data = originalConfigMap.Data
					_, err = current.Update()
					Expect(err).ToNot(HaveOccurred(), "Failed to restore OADP ConfigMap")
				})

				modified := false

				for key, content := range oadpConfigMap.Definition.Data {
					documents, err := kio.FromBytes([]byte(content))
					Expect(err).ToNot(HaveOccurred())

					for _, document := range documents {
						if document.GetKind() != "Backup" || document.GetName() != "target-logging" {
							continue
						}

						err = document.PipeE(
							kyaml.LookupCreate(kyaml.SequenceNode, "spec", "includedNamespaces"),
							kyaml.Append(kyaml.NewScalarRNode(nonexistentNamespace).YNode()),
						)
						Expect(err).ToNot(HaveOccurred())
						modified = true
					}

					updated, err := kio.StringAll(documents)
					Expect(err).ToNot(HaveOccurred())
					oadpConfigMap.Definition.Data[key] = updated
				}

				Expect(modified).To(BeTrue(), "target-logging Backup was not found")

				_, err = oadpConfigMap.Update()
				Expect(err).ToNot(HaveOccurred(), "Failed to update spoke OADP ConfigMap")
			}

			DeferCleanup(func() {
				By("Restoring ACM auto-import")

				managedCluster, err := ocm.PullManagedCluster(
					cnfinittools.TargetHubAPIClient, tsparams.TargetSnoClusterName)
				Expect(err).ToNot(HaveOccurred())

				delete(managedCluster.Definition.Annotations,
					"import.open-cluster-management.io/disable-auto-import")

				_, err = managedCluster.Update()
				Expect(err).ToNot(HaveOccurred(), "Failed to restore ACM auto-import")
			})

			By("Appending Upgrade to the existing IBGU")
			prepIbgu.Definition, err = prepIbgu.Get()
			Expect(err).ToNot(HaveOccurred(), "Failed to fetch Prep IBGU")

			prepIbgu.WithPlan([]string{ibguv1alpha1.Upgrade}, 20, 20)

			err = cnfinittools.TargetHubAPIClient.Update(context.TODO(), prepIbgu.Definition)
			Expect(err).ToNot(HaveOccurred(), "Failed to append Upgrade to IBGU")

			By("Waiting until spoke IBU Upgrade fails")

			Expect(cnfhelper.WaitForSpokeIBU(
				cnfhelper.SpokeUpgradeFailed, 10*time.Minute)).To(Succeed(),
				"Upgrade did not fail after backup fault injection")

			By("Verifying the expected backup failure")

			spokeIBU, err := lca.PullImageBasedUpgrade(cnfinittools.TargetSNOAPIClient)
			Expect(err).ToNot(HaveOccurred(), "Failed to fetch spoke IBU")
			Expect(spokeIBU.Object).ToNot(BeNil())

			Expect(spokeIBU.Object.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", "UpgradeInProgress"),
				HaveField("Reason", "Failed"),
				HaveField("Message", SatisfyAll(
					ContainSubstring("backup"),
					ContainSubstring("target-logging"),
				)),
			)))

			By("Deleting original Prep+Upgrade IBGU")

			Expect(cnfhelper.DeleteIbgus(tsparams.IbguName)).To(Succeed(),
				"Failed to delete original IBGU before Abort")

			upgradeCguName := tsparams.IbguName + "-upgrade-1"
			upgradeCgu := cgu.NewCguBuilder(
				cnfinittools.TargetHubAPIClient, upgradeCguName, cnfhelper.IbguNamespace, 20)
			err = upgradeCgu.WaitUntilDeleted(2 * time.Minute)
			Expect(err).ToNot(HaveOccurred(), "Upgrade CGU was not removed")

			Expect(cnfhelper.WaitForCguManifestWorksDeleted(
				upgradeCguName, cnfhelper.IbguNamespace, 2*time.Minute,
			)).To(Succeed(), "Upgrade ManifestWorks were not removed")

			By("Creating abort IBGU")

			Expect(spokeIBU.Object.Status.ValidNextStages).
				To(ContainElement(lcav1.Stages.Idle), "Abort is not allowed")

			abortIbgu, err := cnfhelper.NewIbgu(tsparams.AbortIbguName).
				WithPlan([]string{ibguv1alpha1.Abort}, 20, 20).
				Create()
			Expect(err).ToNot(HaveOccurred(), "Failed to create abort IBGU")

			By("Waiting until spoke IBU returns to Idle")
			Expect(cnfhelper.WaitForSpokeIBU(cnfhelper.SpokeIdle, 10*time.Minute)).To(Succeed(),
				"spoke IBU did not return to Idle after Abort")

			By("Waiting until abort IBGU completes")
			Expect(cnfhelper.WaitForIbgu(abortIbgu, cnfhelper.IbguCompleted, 10*time.Minute)).To(Succeed(),
				"Abort IBGU did not complete")

			By("Waiting until the spoke is healthy after upgrade abort")
			Expect(cnfhelper.WaitUntilHealthy(cnfhelper.DefaultHealthTimeout)).To(Succeed(),
				"spoke cluster was not healthy after upgrade abort")
		})
	})
