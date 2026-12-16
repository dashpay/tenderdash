# Genesis

The genesis file is the starting point of a chain. An application will populate the `app_state` field in the genesis with their required fields. Tenderdash is not able to validate this section because it is unaware what application state consists of.

## Genesis Fields

- `genesis_time`: The time the blockchain started or will start. If nodes are started before this time they will sit idle until the time specified.
- `chain_id`: The chain identifier. Every chain should have a unique identifier. When conducting a fork based upgrade, we recommend changing the chainid to avoid network or consensus errors.
- `initial_height`: The starting height of the blockchain. When conducting a chain restart to avoid restarting at height 1, the network is able to start at a specified height.
- `consensus_params`
    - `block`
        - `max_bytes`: The max amount of bytes a block can be.
        - `max_gas`: The maximum amount of gas that a block can have.
    - `evidence`
        - `max_age_num_blocks`: After this preset amount of blocks has passed a single piece of evidence is considered invalid.
        - `max_age_duration`: After this preset amount of time has passed a single piece of evidence is considered invalid.
        - `max_bytes`: The max amount of bytes of all evidence included in a block.
    - `validator`
        - `pub_key_types`: Lists the validator consensus key types allowed by the chain. Recognized values are `ed25519`, `secp256k1`, and `bls12381`; the default allows only `bls12381` (BLS12-381).
        - `threshold`: The minimum voting power required to commit a block. Required from consensus version 3. Use `0` for the quorum-type threshold or a positive override. Below version 3 omission also uses the quorum-type threshold. See [voting_power_threshold](data_structures.md#voting_power_threshold).
    - `version`
        - `consensus`: The consensus protocol version (`CONSENSUS_VERSION_*`). It selects the [proposer strategy](../consensus/proposer-selection.md); from version 2 it also enables [proposer liveness and round skipping](../consensus/consensus-proposer-liveness.md). Consensus parameters carry no application version; a legacy `app_version` key still loads but is ignored.
    - `synchrony`
        - `message_delay`: A bound on how long a proposal message may take to reach all validators on a network and still be considered valid.
        - `precision`: A bound on how skewed the proposer's clock may be from any validator on the network while still producing valid proposals.
    - `timeout`
        - `propose`: How long the Tenderdash consensus engine will wait for a proposal block before prevoting nil.
        - `propose_delta`: How much the propose timeout increase with each round.
        - `vote`: How long the consensus engine will wait after receiving +2/3 votes in a round.
        - `vote_delta`: How much the vote timeout increases with each round.
        - `proposer_heartbeat`: From consensus version 2, how often the proposer of a round that waits for transactions sends a heartbeat. Optional below consensus version 3 (see [Parameters](../consensus/consensus-proposer-liveness.md#parameters) for the defaults); (draft) required in a genesis at version 3 or later.
        - `proposer_silence`: From consensus version 2, how long a validator waits without a heartbeat before voting to skip the round. Optional below consensus version 3 (see [Parameters](../consensus/consensus-proposer-liveness.md#parameters) for the defaults); (draft) required in a genesis at version 3 or later.
    - `abci`
        - `recheck_tx`: Whether to run `CheckTx` on all remaining transactions after every execution of a block.
- `validators`
    - This is an array of validators. This validator set is used as the starting validator set of the chain. This field can be empty, if the application sets the validator set in `InitChain`.
- `app_hash`: The applications state root hash. This field does not need to be populated at the start of the chain, the application may provide the needed information via `Initchain`.
- `app_state`: This section is filled in by the application and is unknown to Tenderdash.
