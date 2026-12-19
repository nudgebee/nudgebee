import { render } from '@testing-library/react';
import CloudProviderIcon from '../CloudProviderIcon';

// Every SVG resolves to the same Jest stub, so give each icon a distinct path.
jest.mock('@assets', () => ({
  AWSIcon: 'aws.svg',
  ouAws: 'c_aws.svg',
  ouAzure: 'azure.svg',
  ouGoogle: 'gcp.svg',
  ouK8s: 'k8s.svg',
  SelfHostedIcon: 'self-hosted.svg',
  cloudBlackIcon: 'cloud_black.svg',
}));

const iconSrc = (provider) =>
  render(<CloudProviderIcon cloud_provider={provider} />)
    .container.querySelector('img')
    .getAttribute('src');

describe('CloudProviderIcon', () => {
  it.each([
    ['AWS', 'aws.svg'],
    ['Azure', 'azure.svg'],
    ['GCP', 'gcp.svg'],
    ['K8S', 'k8s.svg'],
  ])('keeps the %s icon', (provider, src) => {
    expect(iconSrc(provider)).toBe(src);
  });

  it('shows the server icon for a self-hosted VM account', () => {
    expect(iconSrc('SelfHosted')).toBe('self-hosted.svg');
  });

  it.each(['SomethingNew', ''])('shows a neutral cloud, not the AWS logo, for an unknown provider %p', (provider) => {
    expect(iconSrc(provider)).toBe('cloud_black.svg');
  });

  it.each([
    ['SelfHosted', 'Self-hosted'],
    ['K8S', 'Kubernetes'],
    ['SomethingNew', 'SomethingNew'],
    ['', 'cloud'],
  ])('labels the %p icon %p', (provider, alt) => {
    expect(
      render(<CloudProviderIcon cloud_provider={provider} />)
        .container.querySelector('img')
        .getAttribute('alt')
    ).toBe(alt);
  });
});
