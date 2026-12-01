// Package deploying holds the steps every release use case builds on: the Planner renders a package
// and plans it against what the runtime has, the Deployer applies a revision (or uninstalls a
// release) as one operation, and Revisions records what is applied, how a revision ended and the
// history it prunes. The use cases (releases, repairs, recovery) call them; they call no use case.
package deploying
