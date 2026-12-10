---
sidebar_position: 4
hide_table_of_contents: true
---

# Configuration Options

This page provides a complete reference of all configuration options available in the Starknet Staking v2 validator.

In addition to the core configuration described in the [Setup](./setup) page, the tool allows for other non-essential customization. You can see all available options by using the `--help` flag:

```bash
# Standalone binary
./build/validator --help

```

## Complete Options Reference

Flags take priority over environment variables, which take priority over the config file. The Config File column is the key path in the JSON file: `reward.claimMaxFee` is `{"reward": {"claimMaxFee": ...}}`. Every option can be set in all three ways, except `--config`: it has no config file key, since it is the path to that file.

```mdx-code-block
import ConfigOptions from "./_config-options.md";
import ExpandableTable from "@site/src/components/ExpandableTable";

<ExpandableTable>
<ConfigOptions />
</ExpandableTable>
```

## Additional Configuration Details

1. **Contract Addresses**: `--staking-contract-address` and `--attest-contract-address` set the staking and attestation contract addresses. On Mainnet and Sepolia they default to the official contracts. On any other network both are required.

2. **Max Retries**: `--max-retries` sets how many times the tool retries getting the information it needs to attest. It can be any positive integer or _"infinite"_, the default, so the tool never stops retrying.

3. **Balance Threshold**: `--balance-threshold` represents the balance amount you want your signer account to be above of. If the auto-claim reward feature is configured, the same threshold also applies to the reward account. Checks are performed after every attestation window ends and if a balance is below the specified amount a warning is emitted. Defaults to 100 STRK.

4. **Log Level**: `--log-level` sets the tool logging level. Defaults to `info`.

5. **Auto-Claim Rewards**: the `--reward-*` options configure the optional automatic claiming of the staking rewards. If any of them is set, `--reward-address`, `--reward-claim-threshold` and exactly one of `--reward-priv-key` or `--reward-signer-url` are required. See [Auto-Claim Rewards](./auto-claim) for the details.

6. **Max Tip**: `--max-tip` caps the tip of the attestation transactions, in FRI per L2 gas unit. The tip is estimated as the average tip of the transactions in the latest block, multiplied by 1.5. A single transaction with an unusually high tip can therefore make the estimate spike, so setting a max tip limits what an attestation can pay. When the estimated tip is above the max tip, the max tip is used instead and a warning is logged. Set it to 0 to never pay a tip. If not set, no limit is applied.

:::warning Low max tip
The tip affects how fast a transaction is included in a block. With no tip, or a max tip well below what other transactions are paying, an attestation may take longer to be included, especially when the network is busy. If it isn't included before the attestation window ends, the attestation is missed.
:::

7. **Sync Check**: `--sync-check` makes the validator check that the node is synced with the chain head. A node that is still syncing delivers old blocks in quick succession, which can make the validator send outdated attestations. Disabled by default. When enabled:
   - At startup, the validator waits until the node is less than 10 blocks behind the chain head, logging the progress once a minute. It also waits while the chain head cannot be read. This wait has no time limit: neither a node that is still syncing nor a chain head that cannot be read counts against `--max-retries`. A request to the node that fails, or gets no answer within 30 seconds, does: the validator starts over, using one retry, and stops when none are left.
   - While running, it compares the node with the chain head every minute. It logs a warning when the node is 10 or more blocks behind, and reports the distance in the `validator_attestation_node_blocks_behind` [metric](./metrics). The validator keeps attesting in either case.

   The chain head is read from the Starknet feeder gateway (`feeder.alpha-mainnet.starknet.io` on Mainnet, `feeder.alpha-sepolia.starknet.io` on Sepolia), so the machine running the validator must be able to reach it over HTTPS. On any other network the feeder gateway is not known and the validator does not start with this option enabled.
