package producer

import (
	"time"

	"github.com/lythka/hao/core/artifact"
)

// Canonical producer operation names registered in Registry.
const (
	// Assemble-time hooks & posts (System RW / System RO)
	OpKernelLink           = "kernel.link"
	OpCryptexSeal          = "cryptex.seal"
	OpCryptexPreflight     = "cryptex.preflight"
	OpRuntimeEmbed         = "runtime.embed"
	OpControlCenterGuards  = "controlcenter.guards"
	OpNativeIdentities     = "identity.native"
	OpHardwareApply        = "hardware.apply"
	OpHardwareIntelKDK     = "hardware.intel_kdk"
	OpAOTLook              = "aot.look"
	OpAOTInstall           = "aot.install"
	OpTahoeInstall         = "donor.tahoe.install"
	OpOpenCoreEarlyKexts   = "efi.opencore.early_kexts"
	OpOpenCoreGeneric      = "efi.opencore.generic"
	OpOpenCoreMergeBack    = "efi.opencore.merge_back"
	OpOpenCoreLiveText     = "efi.opencore.livetext"
	OpOpenCoreBindRepairs  = "efi.opencore.bind_repairs"
	OpOpenCoreAudit        = "efi.opencore.audit"
	OpOpenCoreDropAppleDbl = "efi.opencore.drop_appledouble"

	// Host-side input / donor / shader row builders
	OpDonorApple27         = "donor.apple27"
	OpDonorCompilerService = "donor.compilerservice"
	OpDonorKCBuilder       = "donor.kcbuilder"
	OpDonorKDKExpand       = "donor.kdk.expand"
	OpDonorKDKCheck        = "donor.kdk.check"
	OpDonorLiveText        = "donor.livetext"
	OpDonorMetal27         = "donor.metal27"
	OpDonorOCLP            = "donor.oclp"
	OpDonorTahoe           = "donor.tahoe"
	OpRuntimeArchive       = "runtime.archive"
	OpEFIMake              = "efi.make"
	OpEFIQEMUReference     = "efi.qemu_reference"
	OpMetalMetallib        = "metal.metallib"
	OpMetalQuad            = "metal.quad"

	// External worker helpers (KindHelper, verified against cryptex/conformance)
	OpHelperCacheRebuild = "helper.cache_rebuild"
	OpHelperShaderRepair = "helper.shader_repair"
	OpHelperAOT          = "helper.aot"
	OpHelperShaderCache  = "helper.shader_cache"
	OpHelperIconCache    = "helper.icon_cache"
	OpHelperSeeds        = "helper.seeds"
)

// OpenCoreConfigRel is the EFI-relative path to OpenCore's config.plist.
const OpenCoreConfigRel = "EFI/OC/config.plist"

// AOTToolRel is the System-relative path to the hao AOT generator binary.
const AOTToolRel = "usr/libexec/hao"

// AOTLibDirRel is the System-relative path to libhao dylibs used by the AOT generator.
const AOTLibDirRel = "usr/lib/hao"

// EFIRowName and EFIQEMURowName are the canonical input row names for EFI builds.
const (
	EFIRowName     = "efi_record"
	EFIQEMURowName = "qemu_reference_efi"
	EFIBaseOCLP    = "oclp"
	EFIBaseTested  = "qemu_reference"
	EFIOpenCore    = "opencore"
	EFIOCLPSource  = "oclp_source"
	EFIVirtualSMC  = "virtualsmc_release"
	EFIHFSPlus     = "ocbinarydata_hfsplus"
)

// CryptexSealSettings holds typed settings for pure OpCryptexSeal (zero mutable roots, disk devices, or callbacks).
type CryptexSealSettings struct {
	Recipe          string // "golden-gate-userspace" or "golden-gate-shared-cache-install"
	Phase           string // "prepare", "apply", or ""
	Group           string // Preboot volume group UUID
	TargetModel     string
	TargetData      []byte
	SealedCacheDir  string
	KitInputsDigest string
}

// CryptexPreparePlan is emitted when OpCryptexSeal runs in pure prepare mode with a read-only
// rosetta view: golden-gate-userspace.json is staged in StageDir and Preboot SystemVersion.plist
// copy destinations are declared for disk/image to apply.
type CryptexPreparePlan struct {
	Group                 string
	PrebootVersionTargets []string
}

// CryptexSealPlan is emitted by pure OpCryptexSeal in seal/apply mode.
// All outputs (sealed OS/App images, System records, Data manifests) are staged strictly inside
// private StageDir; disk/image exclusively mutates mounted Preboot, System, and Data volumes.
type CryptexSealPlan struct {
	Group         string   // Preboot volume group UUID
	OSImageStage  string   // StageDir-relative path to sealed OS cryptex image ("preboot/os.dmg")
	AppImageStage string   // StageDir-relative path to sealed App cryptex image ("preboot/app.dmg")
	DataWrites    []string // Data-relative paths staged under StageDir/data/<rel>
	RetirePaths   []string // System-relative provider files retired into the rebuilt cache (also in Delta as VerbRemoved)
}

// HardwareApplySettings holds typed inputs for pure OpHardwareApply.
type HardwareApplySettings struct {
	Now time.Time // optional timestamp for "Time Patched" (zero uses time.Now)
}

// HardwareInstallOp describes one overlay entry from install-map.json to copy/merge onto System.
type HardwareInstallOp struct {
	Operation string
	SrcRel    string
	ParentRel string
	Dest      string
}

// HardwareRename describes a kext relocation on Data.
type HardwareRename struct {
	From string
	To   string
}

// HardwareApplyPlan is the pure plan emitted by OpHardwareApply and executed exclusively by disk/image.
type HardwareApplyPlan struct {
	Body            []byte
	DataRemovals    []string
	DataPrefWrites  []string // relative paths staged under StageDir/data/<rel>
	DataRelocateDir string
	DataRenames     []HardwareRename
	SystemOps       []HardwareInstallOp
	RepairSrcRel    string
	RepairDstRel    string
	RecordStageRel  string
	RecordDstRel    string
}

// HardwareIntelKDKResult holds the excluded and thinned bundle lists from OpHardwareIntelKDK.
type HardwareIntelKDKResult struct {
	Excluded []string
	Thinned  []string
}

// TahoeInstallSettings holds typed inputs for pure OpTahoeInstall.
type TahoeInstallSettings struct {
	Role string
}

// TahoeInstallEntry describes one verified donor manifest entry to install onto a target root.
type TahoeInstallEntry struct {
	Path       string
	Kind       string
	LinkTarget string
	SHA256     string
	UID        uint64
	GID        uint64
	Mode       uint32
	Flags      uint32
	MtimeNS    *int64
	Xattrs     map[string][]byte
}

// TahoeInstallPlan is the verified, sorted plan emitted by pure OpTahoeInstall and executed by disk/image.
type TahoeInstallPlan struct {
	Role         string
	ReplaceRoots []string
	Entries      []TahoeInstallEntry
}

// KernelLinkSettings holds typed inputs for pure OpKernelLink.
type KernelLinkSettings struct {
	Group string // Preboot volume group UUID
}

// KernelLinkPlan is the pure plan emitted by OpKernelLink. When Prelinked is true, the three
// verified kernel collections are staged under StageDir/System/Library/KernelCollections/;
// otherwise the patched kmutil tool (and optional kcbuilder.dylib) is staged under StageDir/tool/.
type KernelLinkPlan struct {
	Group             string
	Prelinked         bool
	NeedsTahoeBuilder bool
	KernelPath        string
	CollectionsDir    string
	BuildDir          string
	Names             []string
	BootNames         []string
}

// RuntimeEmbedSettings holds typed inputs for pure OpRuntimeEmbed.
type RuntimeEmbedSettings struct {
	Recipe string // recipe name (e.g. "hao-runtime", "hao-runtime-fold")
}

// RuntimeInstallFile describes one file staged under StageDir to install onto System.
type RuntimeInstallFile struct {
	Path     string
	Mode     uint32
	Restrict bool
	SHA256   string
}

// RuntimeEmbedPlan is the pure plan emitted by OpRuntimeEmbed and executed by disk/image.
type RuntimeEmbedPlan struct {
	Installs       []RuntimeInstallFile // root/, replace/, and usr/lib/hao/install.json staged under StageDir
	Rewrites       []string             // fat-embedded programs staged under StageDir, rewritten in-place to preserve hard-link inodes
	RewriteAliases []string             // additional embedded/hard-link alias paths whose shared inode is rewritten in-place
	EnsureDirs     []string             // AOT directories to mkdir 0755 root:wheel
	Removals       []string             // stale AOT cache files to remove
	StopErr        error                // non-nil when install.json recorded errors (returned AFTER applying install.json)
}

// AOTProgram describes one program checked or refreshed by AOT producers.
type AOTProgram struct {
	Path string
	UUID string
	Why  string
	Raw  any // opaque producer program record passed back to OpAOTInstall
}

// AOTHelperRequest is the typed JSON request dispatched to OpHelperAOT (aot-worker).
type AOTHelperRequest struct {
	Tool     string   `json:"tool"`
	LibDir   string   `json:"lib_dir"`
	CPU      string   `json:"cpu,omitempty"`
	Programs []string `json:"programs"`
	UUIDs    []string `json:"uuids"`
	Threads  int      `json:"threads,omitempty"`
}

// AOTLookSettings optionally overrides the default AOT program list path,
// cache directory, and target CPU profile for OpAOTLook.
type AOTLookSettings struct {
	ListPath string
	Dir      string
	CPU      string
}

// AOTLookResult holds the survey summary from OpAOTLook.
type AOTLookResult struct {
	Line    string
	Stale   []AOTProgram
	Missing []AOTProgram
}

// AOTInstallSettings holds pure settings for OpAOTInstall (no mutable *os.Root).
type AOTInstallSettings struct {
	Dir      string // optional System-relative cache directory (defaults to usr/lib/hao/aot)
	Programs []AOTProgram
}

// OpenCoreAuditSettings carries pure read-only settings for OpOpenCoreAudit (no mutable *os.Root).
type OpenCoreAuditSettings struct {
	TargetData []byte
}

// KDKCheckSettings holds typed inputs for pure OpDonorKDKCheck.
type KDKCheckSettings struct {
	DonorName string
}

// EFIArchive describes a pinned archive input inside its read-only view for pure OpEFIMake.
type EFIArchive struct {
	File string
	Pin  artifact.Pin
}

// EFIMakeSettings holds typed inputs for pure OpEFIMake (files come via read-only Views, output via StageDir).
type EFIMakeSettings struct {
	RecordFile string
	RecordPin  artifact.Pin
	Base       string
	Name       string
	Settings   map[string]any
	Archives   map[string]EFIArchive
}

// EFIQEMUSettings holds typed filenames inside read-only Views for pure OpEFIQEMUReference.
type EFIQEMUSettings struct {
	OpenCoreFile   string
	OCLPSourceFile string
	HFSPlusFile    string
	VirtualSMCFile string
	ConfigFile     string
}

// Apple27Settings holds typed settings for pure OpDonorApple27.
type Apple27Settings struct {
	Action   string // "userspace", "basesystem", "installer_art", "kernel"
	IPSWFile string
	IPSWPin  artifact.Pin
	ToolFile string
	ToolPin  artifact.Pin
	Commit   string
	OutFile  string
	Pin      artifact.Pin
}

// DonorTahoeSettings holds typed settings for pure OpDonorTahoe.
type DonorTahoeSettings struct {
	PackageFile string
	PackagePin  artifact.Pin
	KDKFile     string
	ToolFile    string
	ToolPin     artifact.Pin
	Commit      string
}

// CarrierEdit describes one byte edit inside a cache file planned by runtime/identity.
type CarrierEdit struct {
	Offset uint64
	Before []byte
	After  []byte
	Reason string
}

// CarrierFile groups edits for one cache file planned by runtime/identity.
type CarrierFile struct {
	Name  string
	Edits []CarrierEdit
}

// OpenCoreBindRepairsResult holds diagnostic JSON records emitted by pure OpOpenCoreBindRepairs.
type OpenCoreBindRepairsResult struct {
	Records map[string][]byte
}

// RowStageResult holds the relative file path staged inside StageDir by pure row-completion producers.
type RowStageResult struct {
	RelPath string
}

// MetalQuadSettings holds typed inputs for pure OpMetalQuad.
type MetalQuadSettings struct {
	WorkerFile   string
	WorkerSHA256 string
}

// KCBuilderSettings holds typed inputs for pure OpDonorKCBuilder.
type KCBuilderSettings struct {
	CacheFile string
	CachePin  artifact.Pin
	RowSHA256 string
	Commit    string
}

// LiveTextSettings holds typed inputs for pure OpDonorLiveText.
type LiveTextSettings struct {
	WorkerFile   string
	WorkerSHA256 string
}

// MetalMetallibSettings holds typed inputs for pure OpMetalMetallib.
type MetalMetallibSettings struct {
	Rows         []string
	WorkerFile   string
	WorkerSHA256 string
	Commit       string
}

// DonorOCLPSettings holds typed inputs for pure OpDonorOCLP.
type DonorOCLPSettings struct {
	SourceFile string
	SourcePin  artifact.Pin
	ImagePath  string
	ImageSHA   string
	Profile    string
	Commit     string
}

// IdentityCarrierResult is the carrier plan passed from runtime/identity to cryptex/seal via wiring.
type IdentityCarrierResult struct {
	Files []CarrierFile
	Text  string
	Data  string
	Stubs int
	Hooks [][2]string
}

// ShaderCacheHelperRequest is the typed request sent to shader-cache-worker.
type ShaderCacheHelperRequest struct {
	Operation     string   `json:"operation"`
	Harvest       string   `json:"harvest,omitempty"`
	UID           int      `json:"uid,omitempty"`
	Base          string   `json:"base,omitempty"`
	Additions     []string `json:"additions,omitempty"`
	ShareAccounts bool     `json:"share_accounts,omitempty"`
	DropDamaged   bool     `json:"drop_damaged,omitempty"`
}

// IconIndexRecordSpec describes one real IconServices v11 store.index record.
type IconIndexRecordSpec struct {
	IconDigest string  `json:"icon_digest"`
	Min        float64 `json:"min"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Scale      uint32  `json:"scale"`
	DescDigest string  `json:"desc_digest"`
	Unit       string  `json:"unit"`
	ExtraHex   string  `json:"extra_hex,omitempty"`
}

// IconCacheHelperRequest is the typed request sent to icon-cache-worker.
type IconCacheHelperRequest struct {
	Operation     string                `json:"operation"`
	Harvest       string                `json:"harvest,omitempty"`
	UID           int                   `json:"uid,omitempty"`
	Index         string                `json:"index,omitempty"`
	Buckets       uint32                `json:"buckets,omitempty"`
	RecordSize    uint32                `json:"record_size,omitempty"`
	RehashBuckets uint32                `json:"rehash_buckets,omitempty"`
	Records       []IconIndexRecordSpec `json:"records,omitempty"`
}

// SeedsHelperRequest is the typed request sent to seeds-worker.
type SeedsHelperRequest struct {
	Operation string   `json:"operation"`
	Harvest   string   `json:"harvest"`
	UID       int      `json:"uid,omitempty"`
	Forbid    []string `json:"forbid,omitempty"`
}
