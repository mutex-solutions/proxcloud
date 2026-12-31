// The bank transfers an operator has not confirmed yet, only those that pay `billId` when it is given.
export function waitingTransfers<T extends { status?: string; billId?: string }>(transfers: T[] | undefined, billId?: string): T[] {
  return (transfers ?? []).filter((t) => t.status === "PENDING" && (!billId || t.billId === billId))
}
