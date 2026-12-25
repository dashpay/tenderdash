package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dashpay/dashd-go/btcjson"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	"github.com/dashpay/tenderdash/crypto/ed25519"
	"github.com/dashpay/tenderdash/crypto/secp256k1"
	"github.com/dashpay/tenderdash/dash/llmq"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	rpchttp "github.com/dashpay/tenderdash/rpc/client/http"
	"github.com/dashpay/tenderdash/types"
)

const (
	randomSeed     int64  = 2308084734268
	proxyPortFirst uint32 = 5701
	networkIPv4           = "10.186.73.0/24"
	networkIPv6           = "fd80:b10c::/48"
	networkPortP2P uint16 = 26656
)

type Mode string
type Protocol string
type Perturbation string

const (
	ModeValidator Mode = "validator"
	ModeFull      Mode = "full"
	ModeLight     Mode = "light"
	ModeSeed      Mode = "seed"

	ProtocolBuiltin  Protocol = "builtin"
	ProtocolFile     Protocol = "file"
	ProtocolGRPC     Protocol = "grpc"
	ProtocolTCP      Protocol = "tcp"
	ProtocolUNIX     Protocol = "unix"
	ProtocolDashCore Protocol = "dashcore"

	PerturbationDisconnect Perturbation = "disconnect"
	PerturbationKill       Perturbation = "kill"
	PerturbationPause      Perturbation = "pause"
	PerturbationRestart    Perturbation = "restart"

	EvidenceAgeHeight int64         = 7
	EvidenceAgeTime   time.Duration = 500 * time.Millisecond

	StateSyncP2P      = "p2p"
	StateSyncRPC      = "rpc"
	StateSyncDisabled = ""
)

// Testnet represents a single testnet.

type ValidatorConfig struct {
	abci.ValidatorUpdate
}

type ValidatorsMap map[*Node]ValidatorConfig
type Testnet struct {
	Name                   string
	File                   string
	Dir                    string
	IP                     *net.IPNet
	InitialHeight          int64
	InitialState           string
	Validators             ValidatorsMap
	ValidatorUpdates       map[int64]ValidatorsMap
	Nodes                  []*Node
	KeyType                string
	Evidence               int
	EvidenceAgeHeight      int64
	EvidenceAgeTime        time.Duration
	LogLevel               string
	TxSize                 int
	ABCIProtocol           Protocol
	PrepareProposalDelayMS int
	ProcessProposalDelayMS int
	CheckTxDelayMS         int
	VoteExtensionDelayMS   int
	FinalizeBlockDelayMS   int
	MaxBlockSize           int64
	MaxEvidenceSize        int64
	// CreateEmptyBlocks is the consensus create-empty-blocks option of every node.
	CreateEmptyBlocks bool
	// CreateEmptyBlocksInterval is the consensus create-empty-blocks-interval
	// option of every node.
	CreateEmptyBlocksInterval time.Duration
	// ProposeNextBlockImmediately makes the application ask for the next height in
	// every FinalizeBlock response.
	ProposeNextBlockImmediately bool
	// BlockSeedInterval makes the application ask for the seed of every block
	// whose height is a multiple of it.
	BlockSeedInterval int64

	// Tenderdash-specific fields
	GenesisCoreHeight         uint32 // InitialCoreHeight is a core height put into genesis file
	InitAppCoreHeight         uint32 // InitAppCoreHeight returned in InitApp response
	ChainLockUpdates          map[int64]int64
	ThresholdPublicKey        crypto.PubKey
	ThresholdPublicKeyUpdates map[int64]crypto.PubKey
	QuorumType                btcjson.LLMQType
	VotingPowerThreshold      uint64
	QuorumHash                crypto.QuorumHash
	QuorumHashUpdates         map[int64]crypto.QuorumHash
	// InitialConsensusVersion sets genesis ConsensusParams.Version.ConsensusVersion.
	InitialConsensusVersion int32
	// ConsensusVersionUpdates maps height to new consensus version (ConsensusParams.Version.ConsensusVersion)
	ConsensusVersionUpdates map[int64]int32
	MaxWitnessBytes         int64
	WitnessRetention        int64
	WitnessMode             string
}

// Node represents a Tenderdash node in a testnet.
type Node struct {
	Name                         string
	Testnet                      *Testnet
	Mode                         Mode
	PrivvalKeys                  map[string]crypto.QuorumKeys
	PrivvalUpdateHeights         map[string]crypto.QuorumHash
	NodeKey                      crypto.PrivKey
	ProTxHash                    crypto.ProTxHash
	IP                           net.IP
	ProxyPort                    uint32
	StartAt                      int64
	Mempool                      string
	StateSync                    string
	Database                     string
	PrivvalProtocol              Protocol
	PersistInterval              uint64
	SnapshotInterval             uint64
	RetainBlocks                 uint64
	SidecarPruning               bool
	SidecarRetention             int64
	P2PMaxConnections            uint16
	P2PMaxOutgoingConnections    uint16
	P2PMaxIncomingConnectionTime time.Duration
	P2PIncomingConnectionWindow  time.Duration
	Seeds                        []*Node
	PersistentPeers              []*Node
	Perturbations                []Perturbation
	LogLevel                     string
	QueueType                    string
	FinalizeHold                 time.Duration
	HasStarted                   bool
}

// LoadTestnet loads a testnet from a manifest file, using the filename to
// determine the testnet name and directory (from the basename of the file).
// The testnet generation must be deterministic, since it is generated
// separately by the runner and the test cases. For this reason, testnets use a
// random seed to generate e.g. keys.
func LoadTestnet(file string) (*Testnet, error) {
	fmt.Printf("loading manifest\n")
	manifest, err := LoadManifest(file)
	fmt.Printf("loaded manifest\n")
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSuffix(file, filepath.Ext(file))

	// Set up resource generators. These must be deterministic.
	netAddress := networkIPv4
	if manifest.IPv6 {
		netAddress = networkIPv6
	}
	_, ipNet, err := net.ParseCIDR(netAddress)
	if err != nil {
		return nil, fmt.Errorf("invalid IP network address %q: %w", netAddress, err)
	}

	ipGen := newIPGenerator(ipNet)
	keyGen := newKeyGenerator(randomSeed)
	proTxHashGen := newProTxHashGenerator(randomSeed + 1)
	quorumHashGen := newQuorumHashGenerator(randomSeed + 2)
	proxyPortGen := newPortGenerator(proxyPortFirst)

	// Set up nodes, in alphabetical order (IPs and ports get same order).
	nodeNames := []string{}
	for name := range manifest.Nodes {
		nodeNames = append(nodeNames, name)
	}
	sort.Strings(nodeNames)

	validatorCount := countValidators(manifest.Nodes)
	fmt.Printf("validator count is %v\n", validatorCount)

	quorumType := manifest.QuorumType
	if quorumType == 0 {
		quorumType = 100
	}

	ld := llmq.MustGenerate(
		genProTxHashes(proTxHashGen, validatorCount),
		llmq.WithSeed(randomSeed),
	)
	quorumHash := quorumHashGen.generate()

	testnet := &Testnet{
		Name:                        filepath.Base(dir),
		File:                        file,
		Dir:                         dir,
		IP:                          ipGen.Network(),
		InitialHeight:               1,
		GenesisCoreHeight:           1,
		InitAppCoreHeight:           0,
		InitialState:                manifest.InitialState,
		Validators:                  ValidatorsMap{},
		ValidatorUpdates:            map[int64]ValidatorsMap{},
		ChainLockUpdates:            map[int64]int64{},
		Nodes:                       []*Node{},
		Evidence:                    manifest.Evidence,
		EvidenceAgeHeight:           EvidenceAgeHeight,
		EvidenceAgeTime:             EvidenceAgeTime,
		KeyType:                     bls12381.KeyType,
		LogLevel:                    manifest.LogLevel,
		TxSize:                      manifest.TxSize,
		ABCIProtocol:                Protocol(manifest.ABCIProtocol),
		PrepareProposalDelayMS:      int(manifest.PrepareProposalDelayMS), //#nosec G115
		ProcessProposalDelayMS:      int(manifest.ProcessProposalDelayMS), //#nosec G115
		CheckTxDelayMS:              int(manifest.CheckTxDelayMS),         //#nosec G115
		VoteExtensionDelayMS:        int(manifest.VoteExtensionDelayMS),   //#nosec G115
		FinalizeBlockDelayMS:        int(manifest.FinalizeBlockDelayMS),   //#nosec G115
		MaxBlockSize:                int64(manifest.MaxBlockSize),         //#nosec G115
		MaxEvidenceSize:             int64(manifest.MaxEvidenceSize),      //#nosec G115
		CreateEmptyBlocks:           true,
		ProposeNextBlockImmediately: manifest.ProposeNextBlockImmediately,
		BlockSeedInterval:           manifest.BlockSeedInterval,
		ThresholdPublicKey:          ld.ThresholdPubKey,
		ThresholdPublicKeyUpdates:   map[int64]crypto.PubKey{},
		QuorumType:                  btcjson.LLMQType(quorumType),
		VotingPowerThreshold:        manifest.VotingPowerThreshold,
		QuorumHash:                  quorumHash,
		QuorumHashUpdates:           map[int64]crypto.QuorumHash{},
		InitialConsensusVersion:     manifest.InitialConsensusVersion,
		ConsensusVersionUpdates:     map[int64]int32{},
		MaxWitnessBytes:             manifest.MaxWitnessBytes,
		WitnessRetention:            manifest.WitnessRetention,
		WitnessMode:                 manifest.WitnessMode,
	}
	if len(manifest.KeyType) != 0 {
		testnet.KeyType = manifest.KeyType
	}
	if manifest.CreateEmptyBlocks != nil {
		testnet.CreateEmptyBlocks = *manifest.CreateEmptyBlocks
	}
	testnet.CreateEmptyBlocksInterval = manifest.CreateEmptyBlocksInterval
	if testnet.TxSize <= 0 {
		testnet.TxSize = 1024
	}
	if manifest.InitialHeight > 0 {
		testnet.InitialHeight = manifest.InitialHeight
	}
	if manifest.EvidenceAgeHeight > 0 {
		testnet.EvidenceAgeHeight = manifest.EvidenceAgeHeight
	}
	if manifest.EvidenceAgeTime > 0 {
		testnet.EvidenceAgeTime = manifest.EvidenceAgeTime
	}
	if testnet.ABCIProtocol == "" {
		testnet.ABCIProtocol = ProtocolBuiltin
	}
	if manifest.GenesisCoreChainLockedHeight > 0 {
		testnet.GenesisCoreHeight = manifest.GenesisCoreChainLockedHeight
	}
	if manifest.InitAppCoreChainLockedHeight > 0 {
		testnet.InitAppCoreHeight = manifest.InitAppCoreChainLockedHeight
	}

	for _, name := range nodeNames {
		fmt.Printf("Creating node: %s\n", name)
		privKey := keyGen.Generate(manifest.KeyType)
		quorumKeys := crypto.QuorumKeys{
			PrivKey:            privKey,
			ThresholdPublicKey: ld.ThresholdPubKey,
		}
		privateKeysMap := make(map[string]crypto.QuorumKeys)
		privateKeysMap[quorumHash.String()] = quorumKeys
		nodeManifest := manifest.Nodes[name]
		node := &Node{
			Name:             name,
			Testnet:          testnet,
			PrivvalKeys:      privateKeysMap,
			NodeKey:          keyGen.Generate("ed25519"),
			IP:               ipGen.Next(),
			ProxyPort:        proxyPortGen.Next(),
			Mode:             ModeValidator,
			Database:         "goleveldb",
			PrivvalProtocol:  ProtocolFile,
			StartAt:          nodeManifest.StartAt,
			Mempool:          nodeManifest.Mempool,
			StateSync:        nodeManifest.StateSync,
			PersistInterval:  1,
			SnapshotInterval: nodeManifest.SnapshotInterval,
			RetainBlocks:     nodeManifest.RetainBlocks,
			SidecarPruning:   nodeManifest.SidecarPruning,
			SidecarRetention: nodeManifest.SidecarRetention,
			Perturbations:    []Perturbation{},
			LogLevel:         manifest.LogLevel,
			QueueType:        manifest.QueueType,
			FinalizeHold:     nodeManifest.FinalizeHold,
		}
		if node.StartAt == testnet.InitialHeight {
			node.StartAt = 0 // normalize to 0 for initial nodes, since code expects this
		}
		if nodeManifest.Mode != "" {
			node.Mode = Mode(nodeManifest.Mode)
		}
		if nodeManifest.Database != "" {
			node.Database = nodeManifest.Database
		}
		if nodeManifest.PrivvalProtocol != "" {
			node.PrivvalProtocol = Protocol(nodeManifest.PrivvalProtocol)
		}
		if nodeManifest.PersistInterval != nil {
			node.PersistInterval = *nodeManifest.PersistInterval
		}
		if nodeManifest.P2PMaxConnections > 0 {
			node.P2PMaxConnections = nodeManifest.P2PMaxConnections
		}
		if nodeManifest.P2PMaxOutgoingConnections > 0 {
			node.P2PMaxOutgoingConnections = nodeManifest.P2PMaxOutgoingConnections
		}
		if nodeManifest.P2PMaxIncomingConnectionTime > 0 {
			node.P2PMaxIncomingConnectionTime = nodeManifest.P2PMaxIncomingConnectionTime
		}
		if nodeManifest.P2PIncomingConnectionWindow > 0 {
			node.P2PIncomingConnectionWindow = nodeManifest.P2PIncomingConnectionWindow
		}

		for _, p := range nodeManifest.Perturb {
			node.Perturbations = append(node.Perturbations, Perturbation(p))
		}
		if nodeManifest.LogLevel != "" {
			node.LogLevel = nodeManifest.LogLevel
		}
		testnet.Nodes = append(testnet.Nodes, node)
	}

	// We do a second pass to set up seeds and persistent peers, which allows graph cycles.
	for _, node := range testnet.Nodes {
		nodeManifest, ok := manifest.Nodes[node.Name]
		if !ok {
			return nil, fmt.Errorf("failed to look up manifest for node %q", node.Name)
		}
		for _, seedName := range nodeManifest.Seeds {
			seed := testnet.LookupNode(seedName)
			if seed == nil {
				return nil, fmt.Errorf("unknown seed %q for node %q", seedName, node.Name)
			}
			node.Seeds = append(node.Seeds, seed)
		}
		for _, peerName := range nodeManifest.PersistentPeers {
			peer := testnet.LookupNode(peerName)
			if peer == nil {
				return nil, fmt.Errorf("unknown persistent peer %q for node %q", peerName, node.Name)
			}
			if peer.Mode == ModeLight {
				return nil, fmt.Errorf("can not have a light client as a persistent peer (for %q)", node.Name)
			}
			node.PersistentPeers = append(node.PersistentPeers, peer)
		}

		// If there are no seeds or persistent peers specified, default to persistent
		// connections to all other full nodes.
		// Seed nodes are an exception here.
		if node.Mode != ModeSeed && len(node.PersistentPeers) == 0 && len(node.Seeds) == 0 {
			for _, peer := range testnet.Nodes {
				if peer.Name == node.Name {
					continue
				}
				if peer.Mode == ModeLight {
					continue
				}
				node.PersistentPeers = append(node.PersistentPeers, peer)
			}
		}
	}
	err = updateNodeParams(
		nodesFilter(testnet.Nodes, shouldHaveName(manifest.Validators)),
		initValidator(
			ld.Iter(),
			quorumHash,
			updateProTxHash(),
			updateGenesisValidators(testnet),
		),
	)
	if err != nil {
		return nil, err
	}
	err = updateNodeParams(
		nodesFilter(testnet.Nodes, shouldNotBeValidator()),
		initAnyNode(ld.ThresholdPubKey, quorumHash),
	)
	if err != nil {
		return nil, err
	}

	heights := make([]int, 0, len(manifest.ValidatorUpdates))
	// We need to do validator updates in order, as we use the previous validator set as the basis of current proTxHashes
	for heightStr := range manifest.ValidatorUpdates {
		height, err := strconv.Atoi(heightStr)
		if err != nil {
			return nil, fmt.Errorf("invalid validator update height %q: %w", heightStr, err)
		}
		heights = append(heights, height)
	}

	sort.Ints(heights)

	// Set up validator updates.
	for _, height := range heights {
		heightStr := strconv.FormatInt(int64(height), 10)
		validators := manifest.ValidatorUpdates[heightStr]
		valUpdate := ValidatorsMap{}
		proTxHashes := make([]crypto.ProTxHash, 0, len(validators))
		for name := range validators {
			node := testnet.LookupNode(name)
			if node == nil {
				return nil, fmt.Errorf("unknown validator %q for update at height %v", name, height)
			}
			if node.ProTxHash == nil {
				node.ProTxHash = proTxHashGen.generate()
				fmt.Printf("Set validator (at update) %s proTxHash to %X\n", node.Name, node.ProTxHash)
			}
			proTxHashes = append(proTxHashes, node.ProTxHash)
		}

		ld = llmq.MustGenerate(proTxHashes, llmq.WithSeed(randomSeed+int64(height)))
		quorumHash := quorumHashGen.generate()

		err = updateNodeParams(
			lookupNodesByProTxHash(testnet, ld.ProTxHashes...),
			initValidator(
				ld.Iter(),
				quorumHash,
				updateValidatorUpdate(valUpdate),
				printInitValidatorInfo(height),
			),
			updatePrivvalUpdateHeights(modifyHeight(height), quorumHash),
		)
		if err != nil {
			return nil, err
		}

		err = updateNodeParams(
			nodesFilter(testnet.Nodes, proTxHashShouldNotBeIn(ld.ProTxHashes)),
			initAnyNode(ld.ThresholdPubKey, quorumHash),
			updatePrivvalUpdateHeights(modifyHeight(height), quorumHash),
		)
		if err != nil {
			return nil, err
		}
		if height == 0 {
			testnet.QuorumHash = quorumHash
			testnet.ThresholdPublicKey = ld.ThresholdPubKey
			testnet.Validators = valUpdate
		}
		testnet.ValidatorUpdates[int64(height)] = valUpdate
		testnet.ThresholdPublicKeyUpdates[int64(height)] = ld.ThresholdPubKey
		testnet.QuorumHashUpdates[int64(height)] = quorumHash
	}

	chainLockSetHeights := make([]int, 0, len(manifest.ChainLockUpdates))
	// We need to do validator updates in order, as we use the previous validator set as the basis of current proTxHashes
	for heightStr := range manifest.ChainLockUpdates {
		height, err := strconv.Atoi(heightStr)
		if err != nil {
			return nil, fmt.Errorf("invalid chain lock update height %q: %w", heightStr, err)
		}
		chainLockSetHeights = append(chainLockSetHeights, height)
	}

	sort.Ints(chainLockSetHeights)

	// Set up chainlock updates.
	for _, height := range chainLockSetHeights {
		heightStr := strconv.FormatInt(int64(height), 10)
		chainLockHeight := manifest.ChainLockUpdates[heightStr]
		testnet.ChainLockUpdates[int64(height)] = chainLockHeight
		fmt.Printf("Set chainlock at height %d / core height is %d\n", height, chainLockHeight)
	}

	for heightStr, cpUpdate := range manifest.ConsensusVersionUpdates {
		height, err := strconv.Atoi(heightStr)
		if err != nil {
			return nil, fmt.Errorf("invalid consensus version update height %q: %w", heightStr, err)
		}
		testnet.ConsensusVersionUpdates[int64(height)] = cpUpdate
	}

	return testnet, testnet.Validate()
}

// Validate validates a testnet.
func (t Testnet) Validate() error {
	if t.Name == "" {
		return errors.New("network has no name")
	}
	if t.IP == nil {
		return errors.New("network has no IP")
	}
	if len(t.Nodes) == 0 {
		return errors.New("network has no nodes")
	}
	switch t.KeyType {
	case "", types.ABCIPubKeyTypeBLS12381:
	default:
		return errors.New("unsupported KeyType")
	}
	switch t.ABCIProtocol {
	case ProtocolBuiltin, ProtocolUNIX, ProtocolTCP, ProtocolGRPC:
	default:
		return fmt.Errorf("invalid ABCI protocol setting %q", t.ABCIProtocol)
	}
	if t.CreateEmptyBlocksInterval < 0 {
		return fmt.Errorf("create_empty_blocks_interval must not be negative, got %v", t.CreateEmptyBlocksInterval)
	}
	if t.BlockSeedInterval < 0 {
		return fmt.Errorf("block_seed_interval must not be negative, got %d", t.BlockSeedInterval)
	}
	if t.InitialConsensusVersion < 0 || t.InitialConsensusVersion > types.MaxConsensusVersion {
		return fmt.Errorf("initial_consensus_version %d outside supported range 0..%d",
			t.InitialConsensusVersion, types.MaxConsensusVersion)
	}
	if t.MaxWitnessBytes < 0 {
		return fmt.Errorf("max_witness_bytes must not be negative, got %d", t.MaxWitnessBytes)
	}
	if t.WitnessRetention < 0 {
		return fmt.Errorf("witness_retention must not be negative, got %d", t.WitnessRetention)
	}
	activatesV3 := t.InitialConsensusVersion >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	for _, version := range t.ConsensusVersionUpdates {
		activatesV3 = activatesV3 || version >= int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	}
	if activatesV3 && (t.MaxWitnessBytes <= 0 || t.WitnessRetention <= 0) {
		return fmt.Errorf("consensus version 3 needs max_witness_bytes and witness_retention above 0, got %d and %d",
			t.MaxWitnessBytes, t.WitnessRetention)
	}
	switch t.WitnessMode {
	case "", "allow", "reject":
	default:
		return fmt.Errorf("invalid witness_mode %q (expected allow or reject)", t.WitnessMode)
	}

	for _, node := range t.Nodes {
		if err := node.Validate(t); err != nil {
			return fmt.Errorf("invalid node %q: %w", node.Name, err)
		}
	}
	return nil
}

// Validate validates a node.
func (n Node) Validate(testnet Testnet) error {
	if n.Name == "" {
		return errors.New("node has no name")
	}
	if n.IP == nil {
		return errors.New("node has no IP address")
	}
	if !testnet.IP.Contains(n.IP) {
		return fmt.Errorf("node IP %v is not in testnet network %v", n.IP, testnet.IP)
	}
	if n.ProxyPort > 0 {
		if n.ProxyPort <= 1024 {
			return fmt.Errorf("local port %v must be >1024", n.ProxyPort)
		}
		for _, peer := range testnet.Nodes {
			if peer.Name != n.Name && peer.ProxyPort == n.ProxyPort {
				return fmt.Errorf("peer %q also has local port %v", peer.Name, n.ProxyPort)
			}
		}
	}
	if n.Mode == "validator" {
		if n.ProTxHash == nil {
			return fmt.Errorf("validator %s must have a proTxHash set", n.Name)
		}
		if len(n.ProTxHash) != crypto.ProTxHashSize {
			return fmt.Errorf("validator %s must have a proTxHash of size 32 (%d)", n.Name, len(n.ProTxHash))
		}
	}
	switch n.StateSync {
	case StateSyncDisabled, StateSyncP2P, StateSyncRPC:
	default:
		return fmt.Errorf("invalid state sync setting %q", n.StateSync)
	}
	switch n.Mempool {
	case "", "v0", "v1":
	default:
		return fmt.Errorf("invalid mempool version %q", n.Mempool)
	}
	switch n.QueueType {
	case "", "priority", "fifo":
	default:
		return fmt.Errorf("unsupported p2p queue type: %s", n.QueueType)
	}
	switch n.Database {
	case "goleveldb", "memdb":
	default:
		return fmt.Errorf("invalid database setting %q", n.Database)
	}
	switch n.PrivvalProtocol {
	case ProtocolFile, ProtocolDashCore:
	default:
		return fmt.Errorf("invalid privval protocol setting %q", n.PrivvalProtocol)
	}

	if n.StartAt > 0 && n.StartAt < n.Testnet.InitialHeight {
		return fmt.Errorf("cannot start at height %v lower than initial height %v",
			n.StartAt, n.Testnet.InitialHeight)
	}
	if n.StateSync != StateSyncDisabled && n.StartAt == 0 {
		return errors.New("state synced nodes cannot start at the initial height")
	}
	// A manifest may leave the evidence age unset or negative, in which case
	// there is no lower bound to enforce; converting it unguarded would wrap it
	// into an enormous unsigned bound that no retain_blocks could satisfy.
	if n.RetainBlocks != 0 && n.Testnet.EvidenceAgeHeight > 0 &&
		n.RetainBlocks < uint64(n.Testnet.EvidenceAgeHeight) {
		return fmt.Errorf("retain_blocks must be greater or equal to max evidence age (%d)",
			n.Testnet.EvidenceAgeHeight)
	}
	if n.PersistInterval == 0 && n.RetainBlocks > 0 {
		return errors.New("persist_interval=0 requires retain_blocks=0")
	}
	if n.PersistInterval > 1 && n.RetainBlocks > 0 && n.RetainBlocks < n.PersistInterval {
		return errors.New("persist_interval must be less than or equal to retain_blocks")
	}
	if n.SnapshotInterval > 0 && n.RetainBlocks > 0 && n.RetainBlocks < n.SnapshotInterval {
		return errors.New("snapshot_interval must be less than er equal to retain_blocks")
	}

	if n.SidecarRetention < 0 {
		return fmt.Errorf("sidecar_retention must not be negative, got %d", n.SidecarRetention)
	}
	if err := n.validateFinalizeHold(testnet); err != nil {
		return err
	}

	for _, perturbation := range n.Perturbations {
		switch perturbation {
		case PerturbationDisconnect, PerturbationKill, PerturbationPause, PerturbationRestart:
		default:
			return fmt.Errorf("invalid perturbation %q", perturbation)
		}
	}

	return nil
}

// validateFinalizeHold checks that a held node exercises block sync from the
// start and that the evidence TestBlockSync_FinalizeHold relies on survives.
func (n Node) validateFinalizeHold(testnet Testnet) error {
	switch {
	case n.FinalizeHold == 0:
		return nil
	case n.FinalizeHold < 0:
		return fmt.Errorf("finalize_hold must not be negative, got %v", n.FinalizeHold)
	case testnet.ABCIProtocol != ProtocolBuiltin:
		// The application samples node metrics in-process.
		return errors.New("finalize_hold requires the builtin ABCI protocol")
	case n.Mode != ModeFull:
		return errors.New("finalize_hold requires mode \"full\"")
	case n.StartAt == 0 || n.StateSync != StateSyncDisabled:
		// Only a late node without state sync block-syncs from the initial height.
		return errors.New("finalize_hold requires start_at and no state sync")
	case n.QueueType != "priority":
		// Only the priority queue exports sent block-request bytes.
		return errors.New("finalize_hold requires queue_type \"priority\"")
	case len(n.Perturbations) > 0:
		// A restart would reset the counters the hold record is compared with.
		return errors.New("finalize_hold cannot be combined with perturbations")
	}
	return nil
}

// LookupNode looks up a node by name. For now, simply do a linear search.
func (t Testnet) LookupNode(name string) *Node {
	for _, node := range t.Nodes {
		if node.Name == name {
			return node
		}
	}
	return nil
}

// LookupNode looks up a node by name. For now, simply do a linear search.
func (t Testnet) LookupNodeByProTxHash(proTxHash crypto.ProTxHash) *Node {
	for _, node := range t.Nodes {
		if bytes.Equal(node.ProTxHash, proTxHash) {
			return node
		}
	}
	return nil
}

// ArchiveNodes returns a list of archive nodes that start at the initial height
// and contain the entire blockchain history. They are used e.g. as light client
// RPC servers.
func (t Testnet) ArchiveNodes() []*Node {
	nodes := []*Node{}
	for _, node := range t.Nodes {
		if !node.Stateless() && node.StartAt == 0 && node.RetainBlocks == 0 {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// IPv6 returns true if the testnet is an IPv6 network.
func (t Testnet) IPv6() bool {
	return t.IP.IP.To4() == nil
}

// HasPerturbations returns whether the network has any perturbations.
func (t Testnet) HasPerturbations() bool {
	for _, node := range t.Nodes {
		if len(node.Perturbations) > 0 {
			return true
		}
	}
	return false
}

// validatorUpdate creates an abci.ValidatorUpdate struct from the current node
func (n *Node) validatorUpdate(pubKey crypto.PubKey) (abci.ValidatorUpdate, error) {
	proTxHash := n.ProTxHash.Bytes()

	power := types.DefaultDashVotingPower

	address := n.AddressP2P(false)
	validatorUpdate := abci.UpdateValidatorProto(proTxHash, pubKey, power, address)
	return validatorUpdate, nil
}

// Address returns a P2P endpoint address for the node.
func (n Node) AddressP2P(withID bool) string {
	ip := n.IP.String()
	if n.IP.To4() == nil {
		// IPv6 addresses must be wrapped in [] to avoid conflict with : port separator
		ip = fmt.Sprintf("[%v]", ip)
	}
	addr := fmt.Sprintf("%v:%d", ip, networkPortP2P)
	if withID {
		addr = fmt.Sprintf("%x@%v", n.NodeKey.PubKey().Address().Bytes(), addr)
	}
	return addr
}

// Address returns an RPC endpoint address for the node.
func (n Node) AddressRPC() string {
	ip := n.IP.String()
	if n.IP.To4() == nil {
		// IPv6 addresses must be wrapped in [] to avoid conflict with : port separator
		ip = fmt.Sprintf("[%v]", ip)
	}
	return fmt.Sprintf("%v:26657", ip)
}

// Client returns an RPC client for a node.
func (n Node) Client() (*rpchttp.HTTP, error) {
	return rpchttp.New(fmt.Sprintf("http://127.0.0.1:%v", n.ProxyPort))
}

// Stateless returns true if the node is either a seed node or a light node
func (n Node) Stateless() bool {
	return n.Mode == ModeLight || n.Mode == ModeSeed
}

// keyGenerator generates pseudorandom keys based on a seed.
type keyGenerator struct {
	random *rand.Rand
}

func newKeyGenerator(seed int64) *keyGenerator {
	//nolint:gosec
	// G404: Use of weak random number generator (math/rand instead of crypto/rand)
	return &keyGenerator{
		random: rand.New(rand.NewSource(seed)),
	}
}

func (g *keyGenerator) Generate(keyType string) crypto.PrivKey {
	seed := make([]byte, bls12381.SeedSize)

	_, err := io.ReadFull(g.random, seed)
	if err != nil {
		panic(err) // this shouldn't happen
	}
	switch keyType {
	case "secp256k1":
		return secp256k1.GenPrivKeySecp256k1(seed)
	case "", "bls12381":
		return bls12381.GenPrivKeyFromSecret(seed)
	case "ed25519":
		return ed25519.GenPrivKeyFromSecret(seed)
	default:
		panic("KeyType not supported") // should not make it this far
	}
}

// portGenerator generates local Docker proxy ports for each node.
type portGenerator struct {
	nextPort uint32
}

func newPortGenerator(firstPort uint32) *portGenerator {
	return &portGenerator{nextPort: firstPort}
}

func (g *portGenerator) Next() uint32 {
	port := g.nextPort
	g.nextPort++
	if g.nextPort == 0 {
		panic("port overflow")
	}
	return port
}

// ipGenerator generates sequential IP addresses for each node, using a random
// network address.
type ipGenerator struct {
	network *net.IPNet
	nextIP  net.IP
}

func newIPGenerator(network *net.IPNet) *ipGenerator {
	nextIP := make([]byte, len(network.IP))
	copy(nextIP, network.IP)
	gen := &ipGenerator{network: network, nextIP: nextIP}
	// Skip network and gateway addresses
	gen.Next()
	gen.Next()
	return gen
}

func (g *ipGenerator) Network() *net.IPNet {
	n := &net.IPNet{
		IP:   make([]byte, len(g.network.IP)),
		Mask: make([]byte, len(g.network.Mask)),
	}
	copy(n.IP, g.network.IP)
	copy(n.Mask, g.network.Mask)
	return n
}

func (g *ipGenerator) Next() net.IP {
	ip := make([]byte, len(g.nextIP))
	copy(ip, g.nextIP)
	for i := len(g.nextIP) - 1; i >= 0; i-- {
		g.nextIP[i]++
		if g.nextIP[i] != 0 {
			break
		}
	}
	return ip
}
