package cell

// MachinesGone is the ConfigMap in the system namespace with the machines
// an admin declared gone (E-229): Node name -> "<unix seconds> <admin>".
// The API adds a machine, the operator moves the apps off it and takes it
// out again once the machine is back or its Node is deleted.
const MachinesGone = "cell-machines-gone"
