// Code generated from Pkl module `fam.base`. DO NOT EDIT.
package base

// How FAM gives secrets to the machines.
//
// The secrets come from one source: a file on the cockpit (`file`), Infisical (`infisical`),
// the output of a command (`command`), or environment variables (`environment`).
// Set exactly one of them.
type Secrets struct {
	// The delivery method. Version 0 supports only `"copy-file"`.
	//
	// FAM writes all secrets into one file on every machine over SSH, with mode `0600`,
	// and exports every variable in new shells.
	Delivery string `pkl:"delivery"`

	// The secrets file on the cockpit, with one `NAME=value` line for each secret.
	//
	// The file must have mode `0600` and must not be inside the project base directory.
	// Keep it `null` when the secrets come from another source.
	File *string `pkl:"file"`

	// Read the secrets from Infisical instead of a file.
	//
	// ```
	// secrets {
	//   infisical {
	//     projectId = "6f1c…"
	//     environment = "prod"
	//     credentials = "~/.config/fam-secrets/infisical.env"
	//   }
	// }
	// ```
	Infisical *Infisical `pkl:"infisical"`

	// Read the secrets from the output of a command on the cockpit, for example the CLI of
	// 1Password, Doppler, or sops. The command prints one `NAME="value"` line for each secret.
	// Each value must be in quotes and on one line.
	//
	// ```
	// secrets {
	//   command { "sops"; "decrypt"; "secrets.env" }
	// }
	// ```
	//
	// The first element is the program, and each other element is one argument. FAM uses no shell,
	// so `~`, `$NAME`, and `|` have no meaning. The command runs in the project base directory,
	// has no terminal, and must end in 60 seconds. Never put a secret into an argument.
	// FAM runs it once for each plan, apply, and verify, and keeps no cache.
	// `fam check` does not run it.
	Command *[]string `pkl:"command"`

	// Read the secrets from the environment of `fam`, for example in CI: the names of the variables.
	//
	// ```
	// secrets {
	//   environment { "GH_TOKEN"; "OPENAI_API_KEY" }
	// }
	// ```
	//
	// Plan, apply, and verify stop when a variable is not set or is empty, and in a shell that
	// loaded `~/.config/fam/env.sh`, because its variables can be old values that FAM wrote.
	Environment *[]string `pkl:"environment"`
}
