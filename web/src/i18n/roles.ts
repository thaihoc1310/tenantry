// Display names of the API role values; the wire values stay OrgOwner, OrgAdmin, OrgMember and TenantOwner.
const labels: Record<string, string> = {
  OrgOwner: 'Tenant Owner',
  OrgAdmin: 'Tenant Admin',
  OrgMember: 'Member',
  TenantOwner: 'Workspace Owner',
}

export function roleLabel(role: string): string {
  return labels[role] ?? role
}
