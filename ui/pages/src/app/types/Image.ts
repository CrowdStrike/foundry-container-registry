export default interface Image {
  name: string;
  description: string;
  latest: string;
  registry: string;
  repository: string;
  // Legacy region-specific repository, absent for images that were never regioned.
  regionedRepository?: string;
  digest: string;
  login: string;
  password: string;
  dockerAuthConfig: string;
  tags: {
    name: string;
    digest: string;
    arch: string[];
    repository: string;
    regioned?: boolean;
  }[];
}
