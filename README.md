# Starknet Staking v2
Validator software written in Go for Starknet staking v2 as specified in [SNIP 28](https://community.starknet.io/t/snip-28-staking-v2-proposal/115250)

> ℹ️ This README offers a basic overview of the Validator tool. For detailed instructions—such as running with Docker, configuring external signing, or setting up a metrics server—please refer to the [official documentation](https://nethermindeth.github.io/starknet-staking-v2/).

## Requirements

- A connection to a [Starknet node or RPC endpoint](https://www.starknet.io/fullnodes-rpc-services/) that serves RPC v0.10 (the `/rpc/v0_10` path on Juno and Pathfinder). For reliability reasons we recommend stakers to host their own nodes. See [Juno](https://github.com/NethermindEth/juno) and [Pathfinder](https://github.com/software-mansion/pathfinder).
- An account with enough funds to pay for the attestation transactions.

## Installation

The tool can be either built from source or pulled from docker. Aditionally we offer pre-compiles, check our [release page](https://github.com/NethermindEth/starknet-staking-v2/releases).

### Building from source

Requires having the latest [GO compiler](https://go.dev/doc/install) version. Once installed run:

```bash
make validator
```

This will compile the project and place the binary in *./build/validator*.

## Validator configuration and execution

To run the validator it needs certain data specified such as the Starknet node to connect to and the operational address of the staker.
This data can be provided through several ways, in order of (decreasing) priority:
1. Command line flags,
2. Environment vars and
3. Configuration file.

### With a configuration file

The validator can be run with:
```bash
./build/validator --config <path_to_config_file>
```

The config file is `.json` which specifies two main fields `provider` and `signer`. For the `provider`, it requires an *http* and *websocket* endpoints to a starknet node that serves RPC v0.10 (the `/rpc/v0_10` path on Juno and Pathfinder). Those endpoints are used to listen information from the network.

For the `signer`, you need to specify the *operational address* and a signing method. 
The signing method can be either internal to the tool or asked externally, based on if you provide a *private key* or an external *url*:
1. By provding a *private key* the program will sign the transactions internally.
2. By providing an external *url* to program from which the validator will ask for signatures, see exactly how [here](#external-signer).
3. Only one of them can be set: providing both is an error and the validator won't start.


A full configuration file looks like this:

```json
{
  "provider": {
      "http": "http://localhost:6060/rpc/v0_10",
      "ws": "ws://localhost:6061/rpc/v0_10"
  },
  "signer": {
      "url": "http://localhost:8080",
      "operationalAddress": "0x123"
  }
}
```

Note that only one signing method can be set, either `url` or `privateKey`. Since the configuration sources are merged field by field, this also applies across sources: e.g. a `url` in the configuration file together with a `--signer-priv-key` flag is an error as well.


### With Environment Variables
Alternatively, similarly as described as the previous section, the validator can be configured using environment vars. The following example using a `.env` file with the following content:

```bash
export PROVIDER_HTTP_URL="http://localhost:6060/rpc/v0_10"
export PROVIDER_WS_URL="ws://localhost:6061/rpc/v0_10"

export SIGNER_EXTERNAL_URL="http://localhost:8080"
export SIGNER_OPERATIONAL_ADDRESS="0x123"
```

Source the enviroment vars and run the validator:

```bash
source path/to/env

./build/validator
```


### With flags
Finally, as a third alternative, you can specify the necessary validation configuration through flags as well:

```bash
./build/validator \
    --provider-http "http://localhost:6060/rpc/v0_10" \
    --provider-ws "ws://localhost:6061/rpc/v0_10" \
    --signer-url "http://localhost:8080" \
    --signer-op-address "0x123"
```


### Mixed configuration approach

Using a combination of both approaches is also valid. Values set by flags will override values set by enviroment flags and values set by enviroment flags will override values set in a configuration file.

```bash
PROVIDER_HTTP_URL="http://localhost:6060/rpc/v0_10" ./build/validator \
    --config <path_to_config_file> \
    --provider-ws "ws://localhost:6061/rpc/v0_10" \
    --signer-url "http://localhost:8080" \
    --signer-op-address "0x123"
```

## Additional configurations

In addition to the configuration described above, the tool allows for other non-essential customization. You can see all available options by using the `--help` flag. Each of them can also be set through an environment variable or the configuration file, see the [configuration options reference](https://nethermindeth.github.io/starknet-staking-v2/configuration-options) for their names:

1. Using specific staking and attestation contract addresses through the `--staking-contract-address` and `--attest-contract-address` flags respectively. If no values are provided, sensible defaults are provided based on the network id (only Mainnet and Sepolia).

2. `--max-tries` allows you to set how many attempts the tool does to get attestation information. It can be set to any positive number or to *infinite* if you want the tool to never stop execution. It's set to *infinite* by default.

3. `--balance-threshold` represents the balance amount you want your signer account to be above of. If the auto-claim reward feature is configured, the same threshold also applies to the reward account. Checks are performed after every attestation window ends and if a balance is below the specified amount a warning is emitted. Defaults to 100 STRK.

4. `--log-level` set's the tool logging level. Defaults to `info`.

5. `--max-tip` caps the tip of the attestation transactions, in FRI per L2 gas unit. When the estimated tip is above it, the max tip is used instead and a warning is logged. Set it to 0 to never pay a tip. Defaults to unlimited.

6. `--sync-check` makes the validator wait at startup until the node is synced with the chain head, and warn when the node falls behind while running. The chain head is read from the Starknet feeder gateway, so the validator must be able to reach it, and it only works on Mainnet and Sepolia. Disabled by default.

## Other features

We offer advance features such as **[external signing](https://nethermindeth.github.io/starknet-staking-v2/external-signer)**, **[monitoring via prometheus](https://nethermindeth.github.io/starknet-staking-v2/metrics)** and **[automatic reward claiming](https://nethermindeth.github.io/starknet-staking-v2/auto-claim)**. 


For further general details of the tool you can reference the [official documentation](https://nethermindeth.github.io/starknet-staking-v2/).



## Contact us

We are the team behind the Juno client. Please don't hesitate to contact us if you have questions or feedback:

- [Telegram](https://t.me/StarknetJuno)
- [Discord](https://discord.com/invite/TcHbSZ9ATd)
- [X(Formerly Twitter)](https://x.com/NethermindStark)

##  License

Starknet Staking v2 is open-source software licensed under the [Apache-2.0 License](https://github.com/NethermindEth/starknet-staking-v2/blob/main/LICENSE).

